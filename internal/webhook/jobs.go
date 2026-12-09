package webhook

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// 003 A (FR-025, FR-026, contracts/deploy-token-jobs.md §3-§4): CI reads and waits for the
// jobs of its app with the credential it already holds, the per-app webhook secret
// ("deploy token"). Only the webhook secret is accepted here: the API token store is never
// consulted, so an adt_ token is a 401 like any unknown secret. The answer never carries
// logs, errorMsg, env or host paths.

// SecretApps resolves a webhook secret hash to its enabled app (*store.AppStore).
type SecretApps interface {
	GetBySecretHash(hash string) (*store.App, error)
}

// JobsConfig wires GET /deploy/v1/jobs/:jobId and GET /deploy/v1/jobs/:jobId/wait.
type JobsConfig struct {
	Apps   SecretApps
	Jobs   ops.JobSource
	Waiter *ops.JobWaiter
	// Limits must be the same value the /webhook handler uses: failed authentications of
	// both count in one window per client IP (no secret-guessing oracle).
	Limits Limits
}

// NewLimits builds the failure window shared by /webhook and /deploy/v1 (30 failures per
// minute per client IP).
func NewLimits(clientIP *auth.ClientIPResolver) Limits {
	return Limits{Failures: auth.NewWindow(maxFailedAuthPerMinute, failedAuthWindow, time.Now), ClientIP: clientIP}.withDefaults()
}

func (l Limits) withDefaults() Limits {
	if l.Failures == nil {
		l.Failures = auth.NewWindow(maxFailedAuthPerMinute, failedAuthWindow, time.Now)
	}
	if l.ClientIP == nil {
		l.ClientIP = auth.NewClientIPResolver(nil)
	}
	return l
}

// Wait timeout (seconds) of the wait endpoint: default 60, 1..600. The server holds at most
// the waiter's MaxHold and then answers the current state with X-Wait-Timeout: true.
const (
	waitDefaultSeconds = 60
	waitMaxSeconds     = 600
	waitRetryAfter     = "5"
)

// deployJobStatus is the DeployJobStatus schema (additionalProperties: false).
type deployJobStatus struct {
	JobID          string  `json:"jobId"`
	AppName        string  `json:"appName"`
	Tag            string  `json:"tag"`
	Trigger        string  `json:"trigger"`
	Status         string  `json:"status"`
	Terminal       bool    `json:"terminal"`
	Phase          string  `json:"phase,omitempty"`
	FailureCode    *string `json:"failureCode"`
	Retryable      *bool   `json:"retryable"`
	Hint           *string `json:"hint"`
	RolledBack     bool    `json:"rolledBack"`
	ArtifactSHA256 string  `json:"artifactSha256,omitempty"`
	CreatedAt      string  `json:"createdAt"`
	StartedAt      *string `json:"startedAt"`
	FinishedAt     *string `json:"finishedAt"`
}

// apiFail answers with the admin API error envelope (schema Error); /deploy/v1 is a new
// endpoint, the legacy WebhookResult error shape stays on /webhook only.
func apiFail(c *app.RequestContext, status int, code, msg string) {
	httpx.WriteError(c, status, code, msg)
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := rfc3339(*t)
	return &s
}

func toDeployJobStatus(a *store.App, d *store.JobDetail) deployJobStatus {
	out := deployJobStatus{
		JobID: d.ID, AppName: a.Name, Tag: d.Tag, Trigger: d.Trigger, Status: d.Status,
		Terminal: store.IsTerminalStatus(d.Status), RolledBack: d.RolledBack, ArtifactSHA256: d.ArtifactSHA256,
		CreatedAt: rfc3339(d.CreatedAt), StartedAt: optTime(d.StartedAt), FinishedAt: optTime(d.FinishedAt),
		Phase: ops.JobPhase(d),
	}
	if code := ops.JobFailureCode(d); code != "" {
		out.FailureCode = &code
		out.Hint, out.Retryable = ops.JobGuidance(code)
	}
	return out
}

// JobHandlers returns the GET handlers of /deploy/v1/jobs/:jobId and .../wait.
func JobHandlers(cfg JobsConfig) (get, wait app.HandlerFunc) {
	cfg.Limits = cfg.Limits.withDefaults()

	get = func(ctx context.Context, c *app.RequestContext) {
		a, ok := cfg.authenticate(c)
		if !ok {
			return
		}
		d, ok := cfg.ownJob(c, a)
		if !ok {
			return
		}
		c.JSON(consts.StatusOK, toDeployJobStatus(a, d))
	}

	wait = func(ctx context.Context, c *app.RequestContext) {
		a, ok := cfg.authenticate(c)
		if !ok {
			return
		}
		timeout, ok := waitTimeout(c)
		if !ok {
			return
		}
		d, ok := cfg.ownJob(c, a)
		if !ok {
			return
		}
		timedOut := false
		if !store.IsTerminalStatus(d.Status) && cfg.Waiter != nil {
			var err error
			d, timedOut, err = cfg.Waiter.Wait(ctx, "deploy:"+a.ID, d.ID, timeout)
			switch {
			case errors.Is(err, ops.ErrTooManyWaits):
				c.Header("Retry-After", waitRetryAfter)
				apiFail(c, consts.StatusTooManyRequests, httpx.CodeRateLimited, "too many concurrent waits")
				return
			case errors.Is(err, store.ErrJobNotFound):
				apiFail(c, consts.StatusNotFound, httpx.CodeNotFound, "job not found")
				return
			case ctx.Err() != nil:
				return // the client went away; nobody reads the answer
			case err != nil:
				slog.Error("deploy job wait failed", "err", err, "request_id", httpx.FromContext(c))
				apiFail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
				return
			}
		}
		c.Header("X-Wait-Timeout", strconv.FormatBool(timedOut))
		c.JSON(consts.StatusOK, toDeployJobStatus(a, d))
	}
	return get, wait
}

// EventDeployTokenJobRead is the audit row of a /deploy/v1 request refused by
// authentication (contracts/deploy-token-jobs.md §6); successful reads are not audited.
const EventDeployTokenJobRead = "deploy_token.job_read"

// refuse answers a refused authentication and writes its audit row.
func refuse(c *app.RequestContext, status int, code, msg string) {
	apiFail(c, status, code, msg)
	auth.AuditRefusal(c, EventDeployTokenJobRead, auth.ActorDeployToken, code, "job_id="+c.Param("jobId"))
}

// authenticate resolves the bearer webhook secret to its enabled app. Failures count in the
// window shared with /webhook; a blocked client IP gets 429 + Retry-After.
func (cfg JobsConfig) authenticate(c *app.RequestContext) (*store.App, bool) {
	ip := cfg.Limits.ClientIP.FromContext(c)
	if blocked, retry := cfg.Limits.Failures.Blocked(ip); blocked {
		secs := int(retry.Round(time.Second) / time.Second)
		if secs < 1 {
			secs = 1
		}
		c.Header("Retry-After", strconv.Itoa(secs))
		refuse(c, consts.StatusTooManyRequests, httpx.CodeRateLimited, "rate limited")
		return nil, false
	}
	secret, ok := strings.CutPrefix(string(c.GetHeader("Authorization")), "Bearer ")
	if !ok || secret == "" {
		cfg.Limits.Failures.Add(ip)
		refuse(c, consts.StatusUnauthorized, httpx.CodeUnauthorized, "unauthorized")
		return nil, false
	}
	a, err := cfg.Apps.GetBySecretHash(store.HashSecret(secret))
	if err != nil {
		slog.Error("deploy token lookup failed", "err", err, "request_id", httpx.FromContext(c))
		apiFail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
		return nil, false
	}
	if a == nil { // unknown secret, API token, or a disabled app
		cfg.Limits.Failures.Add(ip)
		refuse(c, consts.StatusUnauthorized, httpx.CodeUnauthorized, "unauthorized")
		return nil, false
	}
	return a, true
}

// ownJob loads the job of the path; a job of another app is the same 404 as an unknown one
// (no enumeration).
func (cfg JobsConfig) ownJob(c *app.RequestContext, a *store.App) (*store.JobDetail, bool) {
	d, err := cfg.Jobs.GetJobDetail(c.Param("jobId"))
	if errors.Is(err, store.ErrJobNotFound) || (err == nil && d.AppID != a.ID) {
		apiFail(c, consts.StatusNotFound, httpx.CodeNotFound, "job not found")
		return nil, false
	}
	if err != nil {
		slog.Error("deploy job lookup failed", "err", err, "request_id", httpx.FromContext(c))
		apiFail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
		return nil, false
	}
	return d, true
}

// waitTimeout parses ?timeout= (seconds, 1..600, default 60).
func waitTimeout(c *app.RequestContext) (time.Duration, bool) {
	raw := string(c.QueryArgs().Peek("timeout"))
	if raw == "" {
		return waitDefaultSeconds * time.Second, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > waitMaxSeconds {
		apiFail(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "timeout must be an integer from 1 to 600 seconds")
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}
