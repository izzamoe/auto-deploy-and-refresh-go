// Package webhook is the CI-facing POST /webhook endpoint (contracts/webhook.md). It
// was inline in cmd/server; it lives here so it can be tested without package main.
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
	"github.com/izzamoe/auto-deploy/internal/admission"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/httpx"
)

// Failed-authentication limit of the webhook (contracts/webhook.md W3, Q-4, FR-055): 30
// failures per minute per client IP; a blocked IP gets 429 + Retry-After until its
// window clears. Requests with a correct secret are never counted.
const (
	maxFailedAuthPerMinute = 30
	failedAuthWindow       = time.Minute
)

// Limits configures the rate limiter of HandlerWithLimits; zero values pick the defaults.
type Limits struct {
	// Failures counts failed authentications per client IP.
	Failures *auth.Window
	// ClientIP resolves the client address (TRUSTED_PROXY_CIDRS aware).
	ClientIP *auth.ClientIPResolver
	// Idempotency, when set, honours the Idempotency-Key header of /webhook (003 FR-029a);
	// the namespace is the app of the secret.
	Idempotency httpx.IdempotencyStore
}

// Admitter is what the handler needs from the admission service.
type Admitter interface {
	Admit(bearerToken, tag string) admission.AdmissionResult
}

// response is the body of every webhook answer. `code` (W2) is additive: clients that
// predate it ignore it.
type response struct {
	Status string `json:"status"`
	Tag    string `json:"tag,omitempty"`
	Error  string `json:"error,omitempty"`
	Code   string `json:"code,omitempty"`
	// 003 FR-023 (additive): the job handle of a queued or duplicate answer.
	JobID     string `json:"jobId,omitempty"`
	StatusURL string `json:"statusUrl,omitempty"`
	WaitURL   string `json:"waitUrl,omitempty"`
}

// Authenticator is implemented by an Admitter that can check the webhook secret on its own,
// so the handler authenticates BEFORE parsing the body (003 NC-32): a wrong secret with a
// broken body is a 401 that counts toward the failure limit, not a 400.
type Authenticator interface {
	// Authenticate returns the id of the enabled app of the secret, "" for none.
	Authenticate(secret string) (appID string, err error)
}

// jobResponse is a queued/duplicate answer with the job handle (when the admitter knows it).
func jobResponse(status, tag, jobID string) response {
	r := response{Status: status, Tag: tag}
	if jobID != "" {
		r.JobID = jobID
		r.StatusURL = "/deploy/v1/jobs/" + jobID
		r.WaitURL = "/deploy/v1/jobs/" + jobID + "/wait"
	}
	return r
}

func fail(c *app.RequestContext, status int, code, msg string) {
	c.JSON(status, response{Status: "error", Error: msg, Code: code})
}

// Handler returns the POST /webhook handler. Success shapes and the status codes 401,
// 400, 503 are exactly those of the pre-existing contract; the changes are:
//   - W1: a 500 never contains the internal error, only "internal error" (the real error
//     is logged with the request ID);
//   - W2: every error carries `code`;
//   - W6: the request ID middleware (installed by the server) puts X-Request-ID on the
//     response.
func Handler(adm Admitter) app.HandlerFunc { return HandlerWithLimits(adm, Limits{}) }

// HandlerWithLimits is Handler with an explicit rate limiter / client IP resolver.
func HandlerWithLimits(adm Admitter, lim Limits) app.HandlerFunc {
	if lim.Failures == nil {
		lim.Failures = auth.NewWindow(maxFailedAuthPerMinute, failedAuthWindow, time.Now)
	}
	if lim.ClientIP == nil {
		lim.ClientIP = auth.NewClientIPResolver(nil)
	}
	return func(ctx context.Context, c *app.RequestContext) {
		ip := lim.ClientIP.FromContext(c)
		if blocked, retry := lim.Failures.Blocked(ip); blocked {
			secs := int(retry.Round(time.Second) / time.Second)
			if secs < 1 {
				secs = 1
			}
			c.Header("Retry-After", strconv.Itoa(secs))
			fail(c, consts.StatusTooManyRequests, httpx.CodeRateLimited, "rate limited")
			return
		}
		unauthorized := func() {
			lim.Failures.Add(ip)
			fail(c, consts.StatusUnauthorized, httpx.CodeUnauthorized, "unauthorized")
		}
		authHeader := string(c.GetHeader("Authorization"))
		if !strings.HasPrefix(authHeader, "Bearer ") {
			unauthorized()
			return
		}
		appID := ""
		if a, ok := adm.(Authenticator); ok {
			id, err := a.Authenticate(strings.TrimPrefix(authHeader, "Bearer "))
			if err != nil {
				slog.Error("webhook authentication failed", "err", err, "request_id", httpx.FromContext(c))
				fail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
				return
			}
			if id == "" {
				unauthorized()
				return
			}
			appID = id
		}
		key, ok := httpx.IdempotencyKey(c)
		if !ok {
			fail(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "invalid Idempotency-Key (1-128 characters of A-Z a-z 0-9 . _ : -)")
			return
		}
		if key != "" && lim.Idempotency != nil && appID != "" {
			httpx.RunIdempotent(c, lim.Idempotency, "app:"+appID, key, "POST /webhook",
				func(status int, code, msg string, _ bool) { fail(c, status, code, msg) },
				func() { admit(c, adm, authHeader, unauthorized) })
			return
		}
		admit(c, adm, authHeader, unauthorized)
	}
}

// admit parses the body, enqueues through the admission service and answers.
func admit(c *app.RequestContext, adm Admitter, authHeader string, unauthorized func()) {
	{
		var body struct {
			Tag string `json:"tag"`
		}
		if err := c.BindJSON(&body); err != nil || body.Tag == "" {
			fail(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "missing or empty tag")
			return
		}
		result := adm.Admit(strings.TrimPrefix(authHeader, "Bearer "), body.Tag)
		if result.App != nil {
			// 003 FR-017: the audit row of this request names the deploy token's app.
			auth.SetAuditActor(c, auth.ActorDeployToken, result.App.ID)
		}
		switch result.Outcome {
		case admission.OutcomeUnauthorized:
			unauthorized()
		case admission.OutcomeBadRequest:
			if result.Tag == "" {
				fail(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "missing or empty tag")
			} else {
				fail(c, consts.StatusBadRequest, httpx.CodeInvalidTag, "invalid tag")
			}
		case admission.OutcomeStagingNotPassed:
			// 003 FR-057: 400 (not 409) so that the status enum of the webhook contract stays.
			fail(c, consts.StatusBadRequest, httpx.CodeStagingNotPassed, "this tag has not passed on the staging app")
		case admission.OutcomeDuplicate:
			c.JSON(consts.StatusOK, jobResponse("duplicate", body.Tag, result.JobID))
		case admission.OutcomeQueued:
			c.JSON(consts.StatusAccepted, jobResponse("queued", body.Tag, result.JobID))
		case admission.OutcomeError:
			if errors.Is(result.Error, admission.ErrQueueFull) {
				fail(c, consts.StatusServiceUnavailable, httpx.CodeQueueFull, "queue full")
				return
			}
			slog.Error("webhook admission failed", "err", result.Error, "request_id", httpx.FromContext(c))
			fail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
		default:
			slog.Error("webhook: unexpected admission outcome", "outcome", result.Outcome, "request_id", httpx.FromContext(c))
			fail(c, consts.StatusInternalServerError, httpx.CodeInternalError, "internal error")
		}
	}
}
