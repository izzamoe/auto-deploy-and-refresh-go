package admin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/notify"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Outgoing webhooks over REST (003 P, FR-058): the owner names an https URL that is told, signed
// with an HMAC key, about deploys, proposals and crash loops. A session or a legacy_full token
// manages them directly; a scoped token cannot (403 approval_required) and proposes
// outgoing_webhook.config instead. The key is answered once, when the webhook is created, and
// is never listed, audited or logged. The URL may hold a token in its query, so audit rows and
// the proposal summary name the host only.

// Audit events of the outgoing webhooks.
const (
	eventOutgoingWebhookCreated = "outgoing_webhook.created"
	eventOutgoingWebhookDeleted = "outgoing_webhook.deleted"
	outgoingWebhookActionName   = "outgoing_webhook.config"
)

// OutgoingWebhooksHandler serves the outgoing-webhook endpoints.
type OutgoingWebhooksHandler struct {
	store         *store.OutgoingWebhookStore
	allowLoopback bool
}

// NewOutgoingWebhooksHandler builds the handler.
func NewOutgoingWebhooksHandler(s *store.OutgoingWebhookStore) *OutgoingWebhooksHandler {
	return &OutgoingWebhooksHandler{store: s}
}

// AllowLoopbackHTTP lets a loopback http URL be named (tests only).
func (h *OutgoingWebhooksHandler) AllowLoopbackHTTP(on bool) { h.allowLoopback = on }

func (h *OutgoingWebhooksHandler) unavailable(c *app.RequestContext) bool {
	if h == nil || h.store == nil {
		writeError(c, consts.StatusServiceUnavailable, httpx.CodeInternalError, "Outgoing webhooks are not available on this server")
		return true
	}
	return false
}

// OutgoingWebhookResponse is the shape of one webhook in an answer (never the key).
type outgoingWebhookResponse struct {
	ID         string   `json:"id"`
	URL        string   `json:"url"`
	Events     []string `json:"events"`
	Enabled    bool     `json:"enabled"`
	CreatedAt  string   `json:"createdAt"`
	LastStatus int      `json:"lastStatus"`
	LastError  string   `json:"lastError"`
}

func outgoingResponse(w store.OutgoingWebhook) outgoingWebhookResponse {
	return outgoingWebhookResponse{ID: w.ID, URL: w.URL, Events: w.Events, Enabled: w.Enabled,
		CreatedAt: w.CreatedAt.UTC().Format(time.RFC3339), LastStatus: w.LastStatus, LastError: w.LastError}
}

// urlHost names where a URL points without its path and query (they may hold a token).
func urlHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

// validate checks a create request: the URL (https, no user info) and the events.
func (h *OutgoingWebhooksHandler) validate(rawURL string, events []string) []httpx.FieldError {
	var errs []httpx.FieldError
	if err := notify.ValidateURL(rawURL, h.allowLoopback); err != nil {
		errs = append(errs, httpx.FieldError{Field: "url", Code: httpx.CodeValidationFailed, Message: err.Error()})
	}
	for _, e := range events {
		if !slices.Contains(store.OutgoingWebhookEvents, e) {
			errs = append(errs, httpx.FieldError{Field: "events", Code: httpx.CodeValidationFailed,
				Message: fmt.Sprintf("%q is not an event (use %s)", e, strings.Join(store.OutgoingWebhookEvents, ", "))})
		}
	}
	return errs
}

// ListOutgoingWebhooksHertz handles GET /outgoing-webhooks.
func (h *OutgoingWebhooksHandler) ListOutgoingWebhooksHertz(ctx context.Context, c *app.RequestContext) {
	if h.unavailable(c) {
		return
	}
	list, err := h.store.List()
	if err != nil {
		logHandlerError(c, "list outgoing webhooks failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error")
		return
	}
	out := make([]outgoingWebhookResponse, 0, len(list))
	for _, w := range list {
		out = append(out, outgoingResponse(w))
	}
	c.JSON(consts.StatusOK, map[string]any{"webhooks": out})
}

type outgoingCreateRequest struct {
	URL     string   `json:"url"`
	Events  []string `json:"events"`
	Enabled *bool    `json:"enabled"`
}

func writeOutgoingStoreError(c *app.RequestContext, err error) {
	switch {
	case errors.Is(err, store.ErrOutgoingWebhookNotFound):
		writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "Not found")
	case errors.Is(err, store.ErrTooManyOutgoingWebhooks):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Code: httpx.CodeValidationFailed, Message: fmt.Sprintf("at most %d outgoing webhooks; delete one first", store.MaxOutgoingWebhooks)})
	case errors.Is(err, store.ErrInvalidOutgoingWebhook):
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Code: httpx.CodeValidationFailed, Message: "the url or the events are not accepted"})
	default:
		logHandlerError(c, "outgoing webhook operation failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error")
	}
}

// CreateOutgoingWebhookHertz handles POST /outgoing-webhooks.
func (h *OutgoingWebhooksHandler) CreateOutgoingWebhookHertz(ctx context.Context, c *app.RequestContext) {
	if h.unavailable(c) || !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	var body outgoingCreateRequest
	if err := httpx.DecodeStrict(c, &body); err != nil {
		httpx.WriteDecodeError(c, err)
		return
	}
	if errs := h.validate(body.URL, body.Events); len(errs) > 0 {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", errs...)
		return
	}
	enabled := body.Enabled == nil || *body.Enabled
	w, err := h.store.Create(body.URL, body.Events, enabled)
	if err != nil {
		writeOutgoingStoreError(c, err)
		return
	}
	auth.AuditRequest(c, eventOutgoingWebhookCreated, "", "webhookId", w.ID, "host", urlHost(w.URL), "events", strings.Join(w.Events, ","))
	c.JSON(consts.StatusCreated, map[string]any{"webhook": outgoingResponse(*w), "secret": w.Secret, "secretShownOnce": true})
}

// DeleteOutgoingWebhookHertz handles DELETE /outgoing-webhooks/:webhookId.
func (h *OutgoingWebhooksHandler) DeleteOutgoingWebhookHertz(ctx context.Context, c *app.RequestContext) {
	if h.unavailable(c) {
		return
	}
	w, err := h.store.Delete(c.Param("webhookId"))
	if err != nil {
		writeOutgoingStoreError(c, err)
		return
	}
	auth.AuditRequest(c, eventOutgoingWebhookDeleted, "", "webhookId", w.ID, "host", urlHost(w.URL))
	c.JSON(consts.StatusOK, outgoingResponse(*w))
}

// RegisterOutgoingWebhookRoutesHertz mounts the endpoints behind the auth middleware.
func RegisterOutgoingWebhookRoutesHertz(h *server.Hertz, handler *OutgoingWebhooksHandler, authMW app.HandlerFunc) {
	api := h.Group("/admin/api/v1", authMW)
	api.GET("/outgoing-webhooks", handler.ListOutgoingWebhooksHertz)
	api.POST("/outgoing-webhooks", handler.CreateOutgoingWebhookHertz)
	api.DELETE("/outgoing-webhooks/:webhookId", handler.DeleteOutgoingWebhookHertz)
}

// ---- outgoing_webhook.config -----------------------------------------------------------------

// NewOutgoingWebhookAction builds the proposal action that creates or deletes an outgoing webhook
// once the owner approved it (contracts/proposals.md §1, class high). Creating answers the HMAC
// key once, to the token that executes.
func NewOutgoingWebhookAction(h *OutgoingWebhooksHandler) ops.Action {
	return &outgoingWebhookConfigAction{h: h}
}

type outgoingWebhookConfigAction struct{ h *OutgoingWebhooksHandler }

type outgoingWebhookParams struct {
	Op        string   `json:"op"`
	URL       string   `json:"url,omitempty"`
	Events    []string `json:"events,omitempty"`
	Enabled   *bool    `json:"enabled,omitempty"`
	WebhookID string   `json:"webhookId,omitempty"`
}

func (a *outgoingWebhookConfigAction) Name() string        { return outgoingWebhookActionName }
func (a *outgoingWebhookConfigAction) ResultEvent() string { return outgoingWebhookActionName }

func (a *outgoingWebhookConfigAction) Prepare(in ops.PrepareInput) (*ops.Prepared, error) {
	if err := noApp(in.AppID); err != nil {
		return nil, err
	}
	var p outgoingWebhookParams
	if err := strictParams(in.Params, &p); err != nil {
		return nil, err
	}
	params := map[string]any{"op": p.Op}
	switch p.Op {
	case "create":
		if p.WebhookID != "" {
			return nil, paramsInvalid("webhookId is for op delete")
		}
		if errs := a.h.validate(p.URL, p.Events); len(errs) > 0 {
			return nil, fieldErrors(errs)
		}
		list, err := a.h.store.List()
		if err != nil {
			return nil, err
		}
		if len(list) >= store.MaxOutgoingWebhooks {
			return nil, paramsInvalid(fmt.Sprintf("at most %d outgoing webhooks; delete one first", store.MaxOutgoingWebhooks))
		}
		params["url"] = p.URL
		if len(p.Events) > 0 {
			params["events"] = p.Events
		}
		if p.Enabled != nil {
			params["enabled"] = *p.Enabled
		}
	case "delete":
		if p.URL != "" || len(p.Events) > 0 || p.Enabled != nil {
			return nil, paramsInvalid("op delete takes webhookId only")
		}
		if p.WebhookID == "" {
			return nil, paramsInvalid("webhookId is required for op delete")
		}
		if _, err := a.h.store.Get(p.WebhookID); errors.Is(err, store.ErrOutgoingWebhookNotFound) {
			return nil, ops.ErrNotFound
		} else if err != nil {
			return nil, err
		}
		params["webhookId"] = p.WebhookID
	default:
		return nil, paramsInvalid(`op must be "create" or "delete"`)
	}
	pr := &ops.Prepared{Params: params, Class: store.ProposalClassHigh}
	pr.Summary, pr.Diff = a.Describe("", params)
	return pr, nil
}

func (a *outgoingWebhookConfigAction) Describe(_ string, params map[string]any) (string, []ops.DiffField) {
	if params["op"] == "delete" {
		id, _ := params["webhookId"].(string)
		host := ""
		if w, err := a.h.store.Get(id); err == nil {
			host = urlHost(w.URL)
		}
		return "Delete the outgoing webhook " + host, []ops.DiffField{{Field: "webhook", From: str(host + " (" + id + ")"), To: nil}}
	}
	u, _ := params["url"].(string)
	// the owner sees the whole URL (a token in its query is part of what they approve); the
	// summary, which is also announced, names the host only
	diff := []ops.DiffField{{Field: "url", From: nil, To: str(u)}}
	if evs, ok := params["events"]; ok {
		diff = append(diff, ops.DiffField{Field: "events", From: nil, To: str(fmt.Sprint(evs))})
	}
	return "Create an outgoing webhook to " + urlHost(u), diff
}

// Fingerprint covers every outgoing webhook: any change to the set after the approval makes the
// proposal stale.
func (a *outgoingWebhookConfigAction) Fingerprint(string, map[string]any) (string, error) {
	list, err := a.h.store.List()
	if err != nil {
		return "", err
	}
	parts := []string{"outgoing_webhooks"}
	for _, w := range list {
		parts = append(parts, w.ID, w.URL, strings.Join(w.Events, ","), fmt.Sprint(w.Enabled))
	}
	return hashParts(parts...), nil
}

func (a *outgoingWebhookConfigAction) Run(in ops.RunInput) (*ops.ActionResult, error) {
	if in.Params["op"] == "delete" {
		id, _ := in.Params["webhookId"].(string)
		w, err := a.h.store.Delete(id)
		switch {
		case errors.Is(err, store.ErrOutgoingWebhookNotFound):
			return nil, &actionError{"not_found", err}
		case err != nil:
			return nil, err
		}
		return &ops.ActionResult{
			Event: eventOutgoingWebhookDeleted, Attrs: []any{"webhookId", w.ID, "host", urlHost(w.URL)},
			Body:   map[string]any{"status": "deleted", "webhook": outgoingResponse(*w)},
			Stored: map[string]any{"webhookId": w.ID},
		}, nil
	}
	u, _ := in.Params["url"].(string)
	var events []string
	if raw, ok := in.Params["events"].([]any); ok {
		for _, e := range raw {
			if s, ok := e.(string); ok {
				events = append(events, s)
			}
		}
	}
	enabled := true
	if b, ok := in.Params["enabled"].(bool); ok {
		enabled = b
	}
	if errs := a.h.validate(u, events); len(errs) > 0 {
		return nil, &actionError{"validation_failed", errors.New(errs[0].Message)}
	}
	w, err := a.h.store.Create(u, events, enabled)
	switch {
	case errors.Is(err, store.ErrTooManyOutgoingWebhooks), errors.Is(err, store.ErrInvalidOutgoingWebhook):
		return nil, &actionError{"validation_failed", err}
	case err != nil:
		return nil, err
	}
	return &ops.ActionResult{
		Event: eventOutgoingWebhookCreated, Attrs: []any{"webhookId", w.ID, "host", urlHost(w.URL), "events", strings.Join(w.Events, ",")},
		Body:   map[string]any{"status": "created", "webhook": outgoingResponse(*w), "secret": w.Secret, "secretShownOnce": true},
		Stored: map[string]any{"webhookId": w.ID},
	}, nil
}
