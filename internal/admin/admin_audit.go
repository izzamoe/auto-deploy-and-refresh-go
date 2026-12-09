package admin

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// AuditHandler serves GET /admin/api/v1/audit (003 FR-019): the append-only audit log for a
// session or a token with audit:read; a scoped token reads only the rows of its apps.
type AuditHandler struct {
	audit *store.AuditStore
}

// NewAuditHandler builds the handler.
func NewAuditHandler(audit *store.AuditStore) *AuditHandler { return &AuditHandler{audit: audit} }

// auditEntryJSON is the contract schema AuditEntry.
type auditEntryJSON struct {
	ID           int64           `json:"id"`
	At           time.Time       `json:"at"`
	ActorKind    string          `json:"actorKind"`
	UserID       string          `json:"userId,omitempty"`
	TokenID      string          `json:"tokenId,omitempty"`
	TokenName    string          `json:"tokenName,omitempty"`
	AgentName    string          `json:"agentName,omitempty"`
	AgentSession string          `json:"agentSession,omitempty"`
	Event        string          `json:"event"`
	AppID        string          `json:"appId,omitempty"`
	Target       string          `json:"target,omitempty"`
	Params       json.RawMessage `json:"params"`
	Outcome      string          `json:"outcome"`
	FailureCode  string          `json:"failureCode,omitempty"`
	RequestID    string          `json:"requestId,omitempty"`
	IP           string          `json:"ip,omitempty"`
	ProposalID   string          `json:"proposalId,omitempty"`
}

const (
	auditDefaultLimit = 50
	auditMaxLimit     = 200
)

// ListAuditHertz handles GET /admin/api/v1/audit?appId&tokenId&since&until&limit&cursor.
func (h *AuditHandler) ListAuditHertz(ctx context.Context, c *app.RequestContext) {
	var errs []httpx.FieldError
	bad := func(field, msg string) {
		errs = append(errs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: msg})
	}
	f := store.AuditFilter{AppID: string(c.Query("appId")), TokenID: string(c.Query("tokenId"))}
	parseTime := func(field string) time.Time {
		raw := string(c.Query(field))
		if raw == "" {
			return time.Time{}
		}
		v, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			bad(field, field+" must be an RFC 3339 date-time")
		}
		return v
	}
	f.From, f.To = parseTime("since"), parseTime("until")
	limit := auditDefaultLimit
	if raw := string(c.Query("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > auditMaxLimit {
			bad("limit", "limit must be 1-200")
		}
		limit = n
	}
	var cursor int64
	if raw := string(c.Query("cursor")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			bad("cursor", "cursor must be the nextCursor of a previous page")
		}
		cursor = n
	}
	if len(errs) > 0 {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", errs...)
		return
	}
	if f.AppID != "" && !principalAllowsApp(c, f.AppID) {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return
	}
	f.AppIDs = scopedAppFilter(c) // nil: every app

	rows, next, err := h.audit.List(f, cursor, limit)
	if err != nil {
		logHandlerError(c, "list audit failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list the audit log")
		return
	}
	out := make([]auditEntryJSON, 0, len(rows))
	for _, r := range rows {
		params := json.RawMessage(r.ParamsJSON)
		if !json.Valid(params) {
			params = json.RawMessage("{}")
		}
		out = append(out, auditEntryJSON{ID: r.ID, At: r.At, ActorKind: r.ActorKind, UserID: r.UserID, TokenID: r.TokenID, TokenName: r.TokenName,
			AgentName: r.AgentName, AgentSession: r.AgentSession, Event: r.Event, AppID: r.AppID, Target: r.Target, Params: params,
			Outcome: r.Outcome, FailureCode: r.FailureCode, RequestID: r.RequestID, IP: r.IP, ProposalID: r.ProposalID})
	}
	var nextCursor *string
	if next > 0 {
		s := strconv.FormatInt(next, 10)
		nextCursor = &s
	}
	c.JSON(consts.StatusOK, map[string]any{"entries": out, "nextCursor": nextCursor})
}

// RegisterAuditRoutesHertz mounts GET /admin/api/v1/audit behind the auth middleware.
func RegisterAuditRoutesHertz(h *server.Hertz, handler *AuditHandler, auth app.HandlerFunc) {
	h.Group("/admin/api/v1", auth).GET("/audit", handler.ListAuditHertz)
}
