package auth

import (
	"log/slog"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// ToolAudit is the result row of one mutating MCP tool call (003 G, contracts/mcp-tools.md §1): the
// event of the action it performed (never a separate "mcp.<tool>" row, FR-018) with the channel and
// the tool name among its parameters. The caller is the token, not a request, so the row is built
// from the principal and what the transport knew of the request.
type ToolAudit struct {
	Event       string
	Tool        string // without the autodeploy_ prefix
	AppID       string
	Outcome     string // store.AuditOK | AuditFailed | AuditDenied
	FailureCode string
	ProposalID  string
	Target      string
	// Params are names and ids only; a value that looks like a credential is redacted again here.
	Params map[string]any

	RequestID, IP, AgentName, AgentSession string
}

// AuditToolCheck reports whether a row can be written now: the fail-closed probe of FR-022 for a
// tool call, as AuditMutations does for a request. Nil when audit has no store (tests).
func AuditToolCheck() error {
	sink := currentSink()
	if sink == nil {
		return nil
	}
	return sink.Check()
}

// AuditToolCall writes the result row of a tool call made with principal p.
func AuditToolCall(p Principal, a ToolAudit) {
	slog.Info("audit", "event", a.Event, "requestId", a.RequestID, "userId", p.UserID, "ip", a.IP, "channel", "mcp", "tool", a.Tool,
		"outcome", a.Outcome, "failureCode", a.FailureCode, "appId", a.AppID)
	sink := currentSink()
	if sink == nil {
		return
	}
	params := map[string]any{}
	attrs := make([]any, 0, 2*len(a.Params))
	for k, v := range a.Params {
		attrs = append(attrs, k, v)
	}
	red := redactAttrs(attrs)
	for i := 0; i+1 < len(red); i += 2 {
		if key, ok := red[i].(string); ok {
			params[key] = red[i+1]
		}
	}
	params["channel"] = "mcp"
	params["tool"] = a.Tool
	e := &store.AuditEntry{
		Event: a.Event, ActorKind: ActorToken, UserID: p.UserID, TokenID: p.TokenID, TokenName: p.TokenName,
		AgentName: a.AgentName, AgentSession: a.AgentSession, AppID: a.AppID, Target: a.Target, ProposalID: a.ProposalID,
		Outcome: a.Outcome, FailureCode: a.FailureCode, RequestID: a.RequestID, IP: a.IP,
		ParamsJSON: paramsJSON(params),
	}
	if err := sink.Append(e); err != nil {
		slog.Error("audit: write failed", "event", a.Event, "request_id", a.RequestID, "err", err)
	}
}

// CleanAgentHeader is an informative X-Agent-* header value (FR-021) for an audit row: printable
// ASCII, clipped; never used for authorization.
func CleanAgentHeader(v string) string {
	out := make([]byte, 0, len(v))
	for i := 0; i < len(v) && len(out) < maxAgentHeader; i++ {
		if v[i] >= 0x20 && v[i] <= 0x7e {
			out = append(out, v[i])
		}
	}
	return string(out)
}
