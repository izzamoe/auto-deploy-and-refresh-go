package admin

import (
	"context"
	"strconv"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/changelog"
	"github.com/izzamoe/auto-deploy/internal/httpx"
)

// ChangelogHandler serves GET /admin/api/v1/changelog (addendum 003-C, FR-C02): the release
// notes embedded in the binary, newest version first, in pages. The notes belong to the build,
// so the answer is the same for every principal that may read apps.
type ChangelogHandler struct {
	entries []changelog.Entry
	current string // the entry the running build belongs to, "" when none
}

// NewChangelogHandler builds the handler. stamp is the build version (llmstxt.Version): the
// entry it belongs to is marked current.
func NewChangelogHandler(entries []changelog.Entry, stamp string) *ChangelogHandler {
	return &ChangelogHandler{entries: entries, current: changelog.CurrentVersion(stamp, entries)}
}

const (
	changelogDefaultLimit = 20
	changelogMaxLimit     = 100
)

type changelogSectionJSON struct {
	Type  string   `json:"type"`
	Items []string `json:"items"`
}

// changelogEntryJSON is the contract schema ChangelogEntry. date is null for an unreleased
// version.
type changelogEntryJSON struct {
	Version  string                 `json:"version"`
	Date     *string                `json:"date"`
	Current  bool                   `json:"current"`
	Sections []changelogSectionJSON `json:"sections"`
}

// GetChangelogHertz handles GET /admin/api/v1/changelog?cursor&limit.
func (h *ChangelogHandler) GetChangelogHertz(_ context.Context, c *app.RequestContext) {
	var errs []httpx.FieldError
	bad := func(field, msg string) {
		errs = append(errs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: msg})
	}
	limit := changelogDefaultLimit
	if raw := string(c.Query("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > changelogMaxLimit {
			bad("limit", "limit must be 1-100")
		} else {
			limit = n
		}
	}
	start := 0
	if raw := string(c.Query("cursor")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n >= len(h.entries) {
			bad("cursor", "cursor must be the nextCursor of a previous page")
		} else {
			start = n
		}
	}
	if len(errs) > 0 {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", errs...)
		return
	}

	end := min(start+limit, len(h.entries))
	out := make([]changelogEntryJSON, 0, end-start)
	for _, e := range h.entries[start:end] {
		je := changelogEntryJSON{Version: e.Version, Current: e.Version == h.current, Sections: make([]changelogSectionJSON, 0, len(e.Sections))}
		if e.Date != "" {
			d := e.Date
			je.Date = &d
		}
		for _, s := range e.Sections {
			je.Sections = append(je.Sections, changelogSectionJSON{Type: s.Type, Items: s.Items})
		}
		out = append(out, je)
	}
	var nextCursor *string
	if end < len(h.entries) {
		s := strconv.Itoa(end)
		nextCursor = &s
	}
	c.JSON(consts.StatusOK, map[string]any{"entries": out, "nextCursor": nextCursor})
}

// RegisterChangelogRoutesHertz mounts GET /admin/api/v1/changelog behind the auth middleware.
func RegisterChangelogRoutesHertz(h *server.Hertz, handler *ChangelogHandler, auth app.HandlerFunc) {
	h.Group("/admin/api/v1", auth).GET("/changelog", handler.GetChangelogHertz)
}
