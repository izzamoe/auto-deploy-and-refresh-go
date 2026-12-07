package admin

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// JobsHandler serves GET /admin/api/v1/jobs/{jobId} and /wait (003 FR-024, FR-026,
// FR-027): one job with its terminal fields, and a long-poll until it ends. The scope
// middleware already maps a scoped token's foreign job to 404 (AppFromJob); the handler
// checks the job's app again (defence in depth).
type JobsHandler struct {
	apps    *store.AppStore
	jobs    ops.JobSource
	waiter  *ops.JobWaiter
	secrets SecretSource // errorMsg redaction (FR-016); nil = patterns only
}

// NewJobsHandler builds the handler; waiter nil = /wait answers the current state at once.
func NewJobsHandler(apps *store.AppStore, jobs ops.JobSource, waiter *ops.JobWaiter) *JobsHandler {
	return &JobsHandler{apps: apps, jobs: jobs, waiter: waiter}
}

// SetSecretSource gives the handler the secret values to redact from errorMsg.
func (h *JobsHandler) SetSecretSource(src SecretSource) { h.secrets = src }

// jobDetailJSON is the contract schema JobDetail.
type jobDetailJSON struct {
	JobID            string  `json:"jobId"`
	AppID            string  `json:"appId"`
	AppName          string  `json:"appName"`
	Tag              string  `json:"tag"`
	Status           string  `json:"status"`
	Terminal         bool    `json:"terminal"`
	Trigger          string  `json:"trigger"`
	RetryOfJobID     string  `json:"retryOfJobId,omitempty"`
	Phase            string  `json:"phase,omitempty"`
	FailureCode      *string `json:"failureCode"`
	Retryable        *bool   `json:"retryable"`
	Hint             *string `json:"hint"`
	RolledBack       bool    `json:"rolledBack"`
	ArtifactSHA256   string  `json:"artifactSha256,omitempty"`
	ArtifactVerified bool    `json:"artifactVerified"`
	RequestedBy      string  `json:"requestedBy,omitempty"`
	ErrorMsg         string  `json:"errorMsg,omitempty"` // redacted, untrusted text
	CreatedAt        string  `json:"createdAt"`
	StartedAt        *string `json:"startedAt"`
	FinishedAt       *string `json:"finishedAt"`
	DurationMs       *int64  `json:"durationMs"`
}

// Wait timeout (seconds): default 60, 1..600; the server holds at most the waiter's MaxHold.
const (
	jobWaitDefaultSeconds = 60
	jobWaitMaxSeconds     = 600
)

func jobTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func jobTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := jobTime(*t)
	return &s
}

func (h *JobsHandler) detailJSON(d *store.JobDetail, appName string) jobDetailJSON {
	out := jobDetailJSON{
		JobID: d.ID, AppID: d.AppID, AppName: appName, Tag: d.Tag, Status: d.Status,
		Terminal: store.IsTerminalStatus(d.Status), Trigger: d.Trigger, RetryOfJobID: d.RetryOfJobID,
		Phase: ops.JobPhase(d), RolledBack: d.RolledBack, ArtifactSHA256: d.ArtifactSHA256,
		ArtifactVerified: d.ArtifactVerified, RequestedBy: d.RequestedBy,
		CreatedAt: jobTime(d.CreatedAt), StartedAt: jobTimePtr(d.StartedAt), FinishedAt: jobTimePtr(d.FinishedAt),
	}
	if code := ops.JobFailureCode(d); code != "" {
		out.FailureCode = &code
		out.Hint, out.Retryable = ops.JobGuidance(code)
	}
	if d.ErrorMsg != "" {
		out.ErrorMsg = redactorFor(h.secrets, d.AppID).Redact(d.ErrorMsg)
	}
	if d.StartedAt != nil && d.FinishedAt != nil {
		ms := max(d.FinishedAt.Sub(*d.StartedAt).Milliseconds(), 0)
		out.DurationMs = &ms
	}
	return out
}

// loadJob returns the job of the path when the principal may see its app; else 404.
func (h *JobsHandler) loadJob(c *app.RequestContext) (*store.JobDetail, string, bool) {
	d, err := h.jobs.GetJobDetail(c.Param("job_id"))
	if errors.Is(err, store.ErrJobNotFound) || (err == nil && !principalAllowsApp(c, d.AppID)) {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
		return nil, "", false
	}
	if err != nil {
		logHandlerError(c, "load job failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load job")
		return nil, "", false
	}
	name := ""
	if a, err := h.apps.Get(d.AppID); err == nil && a != nil {
		name = a.Name
	}
	return d, name, true
}

// GetJobHertz handles GET /admin/api/v1/jobs/{jobId}.
func (h *JobsHandler) GetJobHertz(ctx context.Context, c *app.RequestContext) {
	d, name, ok := h.loadJob(c)
	if !ok {
		return
	}
	c.JSON(consts.StatusOK, h.detailJSON(d, name))
}

// waitCredential keys the per-credential wait limit: one session user or one API token.
func waitCredential(c *app.RequestContext) string {
	p, ok := auth.PrincipalFrom(c)
	switch {
	case !ok:
		return "anonymous"
	case p.Kind == auth.KindToken:
		return "token:" + p.TokenID
	default:
		return "user:" + p.UserID
	}
}

// WaitJobHertz handles GET /admin/api/v1/jobs/{jobId}/wait?timeout=<seconds>.
func (h *JobsHandler) WaitJobHertz(ctx context.Context, c *app.RequestContext) {
	timeout := time.Duration(jobWaitDefaultSeconds) * time.Second
	if raw := string(c.QueryArgs().Peek("timeout")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > jobWaitMaxSeconds {
			writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
				httpx.FieldError{Field: "timeout", Code: httpx.CodeValidationFailed, Message: "timeout must be an integer from 1 to 600 seconds"})
			return
		}
		timeout = time.Duration(n) * time.Second
	}
	d, name, ok := h.loadJob(c)
	if !ok {
		return
	}
	timedOut := false
	if !store.IsTerminalStatus(d.Status) && h.waiter != nil {
		var err error
		d, timedOut, err = h.waiter.Wait(ctx, waitCredential(c), d.ID, timeout)
		switch {
		case errors.Is(err, ops.ErrTooManyWaits):
			c.Header("Retry-After", "5")
			writeAdminAPIErrorHertz(c, consts.StatusTooManyRequests, "Too many concurrent waits")
			return
		case errors.Is(err, store.ErrJobNotFound):
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
			return
		case ctx.Err() != nil:
			return // the client went away
		case err != nil:
			logHandlerError(c, "wait for job failed", err)
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to wait for the job")
			return
		}
	}
	c.Header("X-Wait-Timeout", strconv.FormatBool(timedOut))
	c.JSON(consts.StatusOK, h.detailJSON(d, name))
}

// RegisterJobRoutesHertz mounts the job routes behind the auth middleware. The path
// parameter is job_id like the existing /jobs/:job_id/logs and /cancel (one router node).
func RegisterJobRoutesHertz(h *server.Hertz, handler *JobsHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/jobs/:job_id", handler.GetJobHertz)
	api.GET("/jobs/:job_id/wait", handler.WaitJobHertz)
}
