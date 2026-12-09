package auth

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 D (FR-017..FR-022, research R-D1): every audit event is also a row of audit_log, and
// every request to a mutation route produces exactly one RESULT row — written by the
// handler (AuditRequest) or, when the handler wrote none, by AuditMutations after it. Rows
// "<event>.attempted" written before a dangerous host action are not result rows.

// AuditSink stores audit rows. Check reports whether a row can be written now (the
// fail-closed probe of FR-022).
type AuditSink interface {
	Check() error
	Append(e *store.AuditEntry) error
}

var auditSink AuditSink

// SetAuditSink installs the audit row store and returns a func restoring the previous one.
// Without a sink audit stays a log line only (v1.18.0 behaviour; tests).
func SetAuditSink(s AuditSink) (restore func()) {
	auditMu.Lock()
	old := auditSink
	auditSink = s
	auditMu.Unlock()
	return func() {
		auditMu.Lock()
		auditSink = old
		auditMu.Unlock()
	}
}

func currentSink() AuditSink {
	auditMu.RLock()
	defer auditMu.RUnlock()
	return auditSink
}

// Context keys of the audit row of a request.
const (
	ctxAuditWritten = "auth.audit.written"
	ctxAuditEvent   = "auth.audit.event"
	ctxAuditParams  = "auth.audit.params"
	ctxAuditActor   = "auth.audit.actor"
	ctxAuditApp     = "auth.audit.app"
)

// Actor kinds of an audit row.
const (
	ActorSession     = "session"
	ActorToken       = "token"
	ActorDeployToken = "deploy_token"
	ActorSystem      = "system"
	ActorAnonymous   = "anonymous"
)

// EventDeployRetry is a retry of a job (003 NC-14: no longer audited as deploy.manual).
const EventDeployRetry = "deploy.retry"

// EventDeployPreflight is a dry run of a deploy (003 I, FR-047): never audited as deploy.manual,
// since nothing is queued.
const EventDeployPreflight = "deploy.preflight"

// EventRollbackRequested is a rollback queued by a caller (003 FR-044). EventDeployRollback is the
// automatic rollback of a failed deploy; the two are different facts.
const EventRollbackRequested = "deploy.rollback_requested"

// EventConfigApplyRequested is an atomic apply of env/args queued by a caller (003 K, FR-049).
const EventConfigApplyRequested = "config.apply_requested"

// EventFeedbackSubmitted is a note an agent left for the owner (003 G, FR-060); the row has its
// id, never its text.
const EventFeedbackSubmitted = "agent.feedback_submitted"

// SetAuditEvent names the result row the middleware writes for this request.
func SetAuditEvent(c *app.RequestContext, event string) { c.Set(ctxAuditEvent, event) }

// SetAuditParams adds parameters (never secret values) to the request's result row.
func SetAuditParams(c *app.RequestContext, params map[string]any) { c.Set(ctxAuditParams, params) }

// SetAuditActor sets the actor of a request no auth middleware authenticated (the webhook
// sets deploy_token) and the app it acts on.
func SetAuditActor(c *app.RequestContext, actorKind, appID string) {
	c.Set(ctxAuditActor, actorKind)
	if appID != "" {
		c.Set(ctxAuditApp, appID)
	}
}

// AuditAttempt writes the helper row "<event>.attempted" before a dangerous host action
// (unit apply, service control, delete app; FR-018). It is not the request's result row.
func AuditAttempt(c *app.RequestContext, event string, attrs ...any) {
	writeRow(c, event+".attempted", store.AuditOK, "", attrs)
}

// AuditRefusal writes the result row of a request refused before any principal was known
// on a route AuditMutations does not cover (a GET), e.g. /deploy/v1 with a wrong deploy
// token (contracts/deploy-token-jobs.md §6): outcome denied, failureCode = the API error
// code of the answer, target = what was asked for (never a credential).
func AuditRefusal(c *app.RequestContext, event, actorKind, failureCode, target string) {
	auditMu.RLock()
	resolver := auditClientIP
	auditMu.RUnlock()
	slog.Info("audit", "event", event, "requestId", httpx.FromContext(c), "userId", "", "ip", resolver.FromContext(c), "outcome", store.AuditDenied, "failureCode", failureCode)
	sink := currentSink()
	if sink == nil {
		return
	}
	SetAuditActor(c, actorKind, "")
	e := entryFor(c, event)
	e.Outcome, e.FailureCode, e.ParamsJSON = store.AuditDenied, failureCode, "{}"
	if target != "" {
		e.Target = target
	}
	if err := sink.Append(e); err != nil {
		slog.Error("audit: write failed", "event", event, "request_id", e.RequestID, "err", err)
	}
	c.Set(ctxAuditWritten, true)
}

// auditOutcomeOf is the outcome of a handler-written event.
func auditOutcomeOf(event string) string {
	switch event {
	case EventLoginFailed, EventRateLimited:
		return store.AuditDenied
	}
	return store.AuditOK
}

func writeRow(c *app.RequestContext, event, outcome, failureCode string, attrs []any) {
	sink := currentSink()
	if sink == nil {
		return
	}
	e := entryFor(c, event)
	e.Outcome, e.FailureCode = outcome, failureCode
	params := map[string]any{}
	if v, ok := c.Get(ctxAuditParams); ok {
		if m, ok := v.(map[string]any); ok {
			for k, val := range m {
				params[k] = val
			}
		}
	}
	if id, ok := params["proposalId"].(string); ok { // set by SetAuditParams for a proposal route
		e.ProposalID = id
		delete(params, "proposalId")
	}
	red := redactAttrs(attrs)
	for i := 0; i+1 < len(red); i += 2 {
		key, _ := red[i].(string)
		if key == "appId" {
			if s, ok := red[i+1].(string); ok && s != "" {
				e.AppID = s
			}
			continue
		}
		if key == "proposalId" { // 003 F: every row of a proposal's life carries its id
			if s, ok := red[i+1].(string); ok {
				e.ProposalID = s
			}
			continue
		}
		params[key] = red[i+1]
	}
	e.ParamsJSON = paramsJSON(params)
	if err := sink.Append(e); err != nil {
		slog.Error("audit: write failed", "event", event, "request_id", e.RequestID, "err", err)
	}
}

// AuditResult writes the request's RESULT row with an explicit outcome and failure code, for a
// handler that knows its change failed after it began (a proposal's action that errored): the
// row carries the action's event name, like the success row would.
func AuditResult(c *app.RequestContext, event, outcome, failureCode string, attrs ...any) {
	auditMu.RLock()
	resolver := auditClientIP
	auditMu.RUnlock()
	base := []any{"event", event, "requestId", httpx.FromContext(c), "ip", resolver.FromContext(c), "outcome", outcome, "failureCode", failureCode}
	slog.Info("audit", append(base, redactAttrs(attrs)...)...)
	if currentSink() != nil {
		writeRow(c, event, outcome, failureCode, attrs)
		c.Set(ctxAuditWritten, true)
	}
}

// paramsJSON encodes the parameters with every string value passed through the redactor
// patterns (a careless parameter can still not carry a credential).
func paramsJSON(params map[string]any) string {
	for k, v := range params {
		if s, ok := v.(string); ok {
			params[k] = redact.Text(s)
		}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

const maxAgentHeader = 64

// agentHeader is an informative X-Agent-* header (FR-021): printable ASCII, clipped; never
// used for authorization.
func agentHeader(c *app.RequestContext, name string) string {
	v := string(c.GetHeader(name))
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, v)
	if len(v) > maxAgentHeader {
		v = v[:maxAgentHeader]
	}
	return v
}

func entryFor(c *app.RequestContext, event string) *store.AuditEntry {
	auditMu.RLock()
	resolver := auditClientIP
	auditMu.RUnlock()
	e := &store.AuditEntry{
		Event:        event,
		RequestID:    httpx.FromContext(c),
		IP:           resolver.FromContext(c),
		AgentName:    agentHeader(c, "X-Agent-Name"),
		AgentSession: agentHeader(c, "X-Agent-Session"),
		ActorKind:    ActorAnonymous,
	}
	if p, ok := PrincipalFrom(c); ok {
		e.UserID = p.UserID
		switch p.Kind {
		case KindSession:
			e.ActorKind = ActorSession
		case KindToken:
			e.ActorKind, e.TokenID, e.TokenName = ActorToken, p.TokenID, p.TokenName
		}
	} else if v, ok := c.Get(ctxAuditActor); ok {
		if s, ok := v.(string); ok {
			e.ActorKind = s
		}
	}
	if v, ok := c.Get(ctxAuditApp); ok {
		e.AppID, _ = v.(string)
	}
	template := c.FullPath()
	switch {
	case e.AppID != "":
	case strings.Contains(template, "/apps/:id"):
		e.AppID = c.Param("id")
	case strings.Contains(template, "/apps/:app_id"):
		e.AppID = c.Param("app_id")
	}
	var target []string
	for _, p := range []string{"job_id", "action", "name", "proposal_id"} {
		if v := c.Param(p); v != "" {
			target = append(target, p+"="+v)
		}
	}
	if strings.Contains(template, "/history/:id") || strings.Contains(template, "/tokens/:id") {
		target = append(target, "id="+c.Param("id"))
	}
	e.Target = strings.Join(target, ",")
	return e
}

// isMCPEndpoint reports whether the request is for the /mcp JSON-RPC endpoint.
func isMCPEndpoint(c *app.RequestContext) bool {
	return c.FullPath() == "/mcp" || string(c.Path()) == "/mcp"
}

func isMutationMethod(m string) bool {
	switch m {
	case "POST", "PUT", "PATCH", "DELETE":
		return true
	}
	return false
}

// AuditMutations is the global middleware of FR-018/FR-022 (installed after RequestID):
// before a mutation it checks that an audit row can be written (else 503, nothing runs);
// after it, it writes the request's result row unless the handler already did.
func AuditMutations() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		sink := currentSink()
		if sink == nil || !isMutationMethod(string(c.Method())) {
			c.Next(ctx)
			return
		}
		if isMCPEndpoint(c) {
			// 003 T090 (contracts/mcp-tools.md §1): one POST /mcp carries a tool call that may change
			// something or only read. The tool layer audits a change itself (AuditToolCall, fail
			// closed per call) and a read writes no row; what the middleware still records is a
			// refusal of the transport (no or bad token, rate limit) as a denied row.
			c.Next(ctx)
			if _, done := c.Get(ctxAuditWritten); !done {
				switch c.Response.StatusCode() {
				case 401, 403, 429:
					writeRow(c, "api.request", store.AuditDenied, "", nil)
				}
			}
			return
		}
		if err := sink.Check(); err != nil {
			slog.Error("audit: store unavailable; refusing the change (fail closed)", "err", err, "request_id", httpx.FromContext(c))
			httpx.WriteError(c, 503, httpx.CodeInternalError, "The audit log is unavailable; the change was not made")
			c.Abort()
			return
		}
		c.Next(ctx)
		if _, done := c.Get(ctxAuditWritten); done {
			return
		}
		status := c.Response.StatusCode()
		outcome, code := store.AuditOK, ""
		if status >= 400 {
			outcome = store.AuditFailed
			if status == 401 || status == 403 || status == 429 {
				outcome = store.AuditDenied
			}
			var body struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(c.Response.Body(), &body) == nil {
				code = body.Code
			}
		}
		event := ""
		if v, ok := c.Get(ctxAuditEvent); ok {
			event, _ = v.(string)
		}
		if event == "" {
			event = routeEvent(string(c.Method()), c.FullPath())
		}
		writeRow(c, event, outcome, code, nil)
	}
}

// routeEvent names the result row of a mutation route no handler audited (the v1 path and
// its pre-v1 alias share the name).
func routeEvent(method, template string) string {
	rest := strings.TrimPrefix(strings.TrimPrefix(template, "/admin/api/v1"), "/admin/api")
	switch method + " " + rest {
	case "POST /session":
		return "auth.login"
	case "DELETE /session":
		return EventLogout
	case "POST /tokens":
		return EventTokenCreated
	case "DELETE /tokens/:id":
		return EventTokenRevoked
	case "POST /account/password":
		return EventPasswordChanged
	case "POST /account/username":
		return EventUsernameChanged
	case "POST /account/sessions/revoke-all":
		return EventSessionsRevoked
	case "POST /apps":
		return EventAppCreated
	case "PUT /apps/:id":
		return EventAppUpdated
	case "DELETE /apps/:id":
		return EventAppDeleted
	case "POST /apps/:id/toggle":
		return "app.toggled"
	case "POST /apps/:id/webhook-secret/rotate":
		return EventAppSecretRotated
	case "POST /apps/:id/deploy":
		return EventDeployManual
	case "POST /apps/:id/rollback":
		return EventRollbackRequested
	case "POST /apps/:id/config/apply":
		return EventConfigApplyRequested
	case "POST /feedback":
		return EventFeedbackSubmitted
	case "POST /history/:id/retry":
		return EventDeployRetry
	case "POST /jobs/:job_id/cancel", "POST /apps/:app_id/cancel":
		return EventDeployCancel
	case "PUT /apps/:id/env", "PATCH /apps/:id/env":
		return "app.env_changed"
	case "POST /apps/:id/env/:name/reveal":
		return EventAppSecretRevealed
	case "PUT /apps/:id/args":
		return "app.args_changed"
	case "POST /apps/:id/service-unit/apply":
		return "service_unit.applied"
	case "POST /apps/:id/service/:action":
		return "service.control"
	case "POST /github":
		return "settings.github_changed"
	case "PUT /settings/gitlab":
		return "settings.gitlab_changed"
	case "POST /telegram":
		return "settings.telegram_changed"
	case "POST /webhook":
		return "deploy.webhook"
	case "POST /outgoing-webhooks":
		return "outgoing_webhook.created"
	case "DELETE /outgoing-webhooks/:webhookId":
		return "outgoing_webhook.deleted"
	case "POST /manifests/plan":
		return "manifest.planned"
	case "POST /manifests/apply":
		return "manifest.applied"
	case "POST /proposals":
		return "proposal.created"
	case "POST /proposals/:proposal_id/approve":
		return "proposal.approved"
	case "POST /proposals/:proposal_id/reject":
		return "proposal.rejected"
	case "POST /proposals/:proposal_id/execute":
		return "proposal.executed"
	}
	return "api.request"
}
