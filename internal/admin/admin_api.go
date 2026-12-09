package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/httpx"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

type AdminAPIHandler struct {
	store   *store.AppStore
	queue   *store.DeployQueue
	deploy  *ops.Deploy // 003 R-ARCH1: the enqueue rules live in internal/ops
	tracker *progress.ProgressTracker
	cancel  *cancel.CancelService
	// now is the clock of /stats; tests freeze it.
	now func() time.Time
	// secrets redacts job logs and errorMsg (003 FR-016); nil = patterns only.
	secrets SecretSource
	idem    httpx.IdempotencyStore // nil: Idempotency-Key is ignored
	// preflight answers POST /apps/{id}/deploy?dryRun=true; nil: 501.
	preflight *ops.Preflight
	// rollback answers POST /apps/{id}/rollback; nil: 501.
	rollback *ops.Rollback
	// configApply answers POST /apps/{id}/config/apply; nil: 501.
	configApply *ops.ConfigApply
	// feedback answers POST /feedback and diagnose answers GET /apps/{id}/diagnose; nil: 501.
	feedback *store.FeedbackStore
	diagnose *ops.Diagnose
	eventPublisher
}

// SetSecretSource gives the handler the secret values to redact from what it shows.
func (h *AdminAPIHandler) SetSecretSource(src SecretSource) { h.secrets = src }

// SetIdempotencyStore enables Idempotency-Key on the manual deploy (003 FR-029a).
func (h *AdminAPIHandler) SetIdempotencyStore(st httpx.IdempotencyStore) { h.idem = st }

// eventPublisher gives a handler the protocol-3 publisher (plan.md section 4). Handlers
// publish only after their change is committed; without a publisher nothing is sent.
type eventPublisher struct {
	events events.Publisher
}

// SetEventPublisher attaches the publisher of mutation events (the admin event hub).
func (p *eventPublisher) SetEventPublisher(pub events.Publisher) { p.events = pub }

// publish sends the events with the origin of the request: the clientId the tab put in
// X-Admin-Client, when valid (contracts/admin-api.v1-revisi.md).
func (p *eventPublisher) publish(c *app.RequestContext, evs ...events.Event) {
	if p.events == nil {
		return
	}
	origin := events.ValidOrigin(string(c.GetHeader(events.OriginHeader)))
	for _, e := range evs {
		e.Origin = origin
		p.events.PublishEvent(e)
	}
}

// refreshService asks for an immediate systemd state round for the app (service topic).
func (p *eventPublisher) refreshService(appID string) {
	if p.events != nil {
		p.events.RefreshService(appID)
	}
}

func NewAdminAPIHandler(store *store.AppStore, queue *store.DeployQueue, tracker *progress.ProgressTracker, cancel *cancel.CancelService) *AdminAPIHandler {
	return &AdminAPIHandler{store: store, queue: queue, deploy: ops.NewDeploy(store, queue), tracker: tracker, cancel: cancel, now: time.Now}
}

// adminAPIErrorResponse is the one error envelope of the admin API (FR-021):
// {status:"error", code, error, errors:[{field?, code, message}], requestId}.
type adminAPIErrorResponse = httpx.APIError

type adminAPIStatusResponse struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type adminAPIAppRequest struct {
	Name          string `json:"name"`
	Secret        string `json:"secret"`
	WebhookSecret string `json:"webhookSecret"`
	BinaryPath    string `json:"binaryPath"`
	ServiceName   string `json:"serviceName"`
	GithubRepo    string `json:"githubRepo"`
	ArtifactName  string `json:"artifactName"`
	Enabled       *bool  `json:"enabled"`
	// Provider is the release provider, "github" or "gitlab" (specs/003). On create
	// "" means github; on update "" keeps the stored provider.
	Provider string `json:"provider"`
	// Per-app deploy settings (FR-042, FR-045, FR-047). On update an absent field keeps
	// the stored value; on create an absent field takes the default.
	RunAsUser     *string `json:"runAsUser"`
	Hardening     *bool   `json:"hardening"`
	HealthURL     *string `json:"healthUrl"`
	RequireDigest *bool   `json:"requireDigest"`
	// Phase-3 health policy (FR-053): absent keeps the stored value (update) or takes
	// the default (create: 30 s startup, no soak).
	StartupTimeoutSec *int `json:"startupTimeoutSec"`
	SoakSec           *int `json:"soakSec"`
	// Staging pair (FR-057): absent keeps the stored value (update) or takes the default
	// (create: none). An empty stagingAppId clears the pair.
	StagingAppID       *string `json:"stagingAppId"`
	RequireStagingPass *bool   `json:"requireStagingPass"`
	// EnvVars and Args are accepted by create only (FR-028): the app, its env and its
	// args are written in one transaction. update ignores them (own endpoints).
	EnvVars []adminAPIEnvVarRequest `json:"envVars"`
	Args    []string                `json:"args"`
}

type adminAPIEnvVarRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (r adminAPIAppRequest) webhookSecret() string {
	if r.Secret != "" {
		return r.Secret
	}
	return r.WebhookSecret
}

type adminAPIDeployRequest struct {
	Tag string `json:"tag"`
}

type adminAPIToggleRequest struct {
	Enabled *bool `json:"enabled"`
}

type adminAPIAppResponse struct {
	ID                   string                    `json:"id"`
	Name                 string                    `json:"name"`
	BinaryPath           string                    `json:"binaryPath"`
	ServiceName          string                    `json:"serviceName"`
	GithubRepo           string                    `json:"githubRepo"`
	ArtifactName         string                    `json:"artifactName"`
	Provider             string                    `json:"provider"`
	Enabled              bool                      `json:"enabled"`
	RunAsUser            string                    `json:"runAsUser"`
	Hardening            bool                      `json:"hardening"`
	HealthURL            string                    `json:"healthUrl"`
	RequireDigest        bool                      `json:"requireDigest"`
	StartupTimeoutSec    int                       `json:"startupTimeoutSec"`
	SoakSec              int                       `json:"soakSec"`
	StagingAppID         string                    `json:"stagingAppId"`
	RequireStagingPass   bool                      `json:"requireStagingPass"`
	CreatedAt            time.Time                 `json:"createdAt"`
	UpdatedAt            time.Time                 `json:"updatedAt"`
	LastDeployTag        string                    `json:"lastDeployTag,omitempty"`
	LastDeployStatus     string                    `json:"lastDeployStatus,omitempty"`
	LastDeployTime       *time.Time                `json:"lastDeployTime,omitempty"`
	LastJobID            string                    `json:"lastJobId,omitempty"`
	LastJobStatus        string                    `json:"lastJobStatus,omitempty"`
	LastDownloadBytes    int64                     `json:"lastDownloadBytes,omitempty"`
	LastDownloadSpeedBPS float64                   `json:"lastDownloadSpeedBps,omitempty"`
	LiveProgress         *adminAPIProgressResponse `json:"liveProgress,omitempty"`
}

type adminAPIProgressResponse struct {
	AppID           string    `json:"appId"`
	JobID           string    `json:"jobId"`
	Tag             string    `json:"tag"`
	Phase           string    `json:"phase"`
	DownloadedBytes int64     `json:"downloadedBytes"`
	TotalBytes      int64     `json:"totalBytes"`
	SpeedBPS        float64   `json:"speedBps"`
	Percent         float64   `json:"percent"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type adminAPIJobResponse struct {
	ID                 string                    `json:"id"`
	AppID              string                    `json:"appId"`
	AppName            string                    `json:"appName,omitempty"`
	AppEnabled         bool                      `json:"appEnabled"`
	Tag                string                    `json:"tag"`
	Status             string                    `json:"status"`
	Trigger            string                    `json:"trigger"`
	RetryOfJobID       string                    `json:"retryOfJobId,omitempty"`
	ErrorMsg           string                    `json:"errorMsg,omitempty"`
	DownloadBytes      int64                     `json:"downloadBytes"`
	DownloadDurationMs int64                     `json:"downloadDurationMs"`
	DownloadSpeedBPS   float64                   `json:"downloadSpeedBps"`
	CreatedAt          time.Time                 `json:"createdAt"`
	UpdatedAt          time.Time                 `json:"updatedAt"`
	LiveProgress       *adminAPIProgressResponse `json:"liveProgress,omitempty"`
	// RolledBack is set only where it is known (the recent jobs of /stats).
	RolledBack *bool `json:"rolledBack,omitempty"`
}

type adminAPICancelJobResponse struct {
	JobID         string               `json:"jobId"`
	AppID         string               `json:"appId,omitempty"`
	PreviousState string               `json:"previousState,omitempty"`
	Status        string               `json:"status"`
	Outcome       cancel.CancelOutcome `json:"outcome"`
	Message       string               `json:"message,omitempty"`
}

type adminAPICancelAppResponse struct {
	AppID           string                      `json:"appId"`
	Total           int                         `json:"total"`
	Pending         int                         `json:"pending"`
	Active          int                         `json:"active"`
	Terminal        int                         `json:"terminal"`
	Unknown         int                         `json:"unknown"`
	PendingCanceled int                         `json:"pendingCanceled"`
	ActiveSignaled  int                         `json:"activeSignaled"`
	AlreadyTerminal int                         `json:"alreadyTerminal"`
	Requested       []adminAPICancelJobResponse `json:"requested"`
}

func (h *AdminAPIHandler) jobResponses(app *store.App, jobs []store.JobRecord) []adminAPIJobResponse {
	resp := make([]adminAPIJobResponse, 0, len(jobs))
	for _, job := range jobs {
		resp = append(resp, jobResponse(app, job, h.tracker))
	}
	return resp
}

func (h *AdminAPIHandler) updateApp(id string, body adminAPIAppRequest, provider string, enabled bool) error {
	return h.store.UpdateApp(id, store.AppUpdate{
		Name: body.Name, Secret: body.webhookSecret(),
		BinaryPath: body.BinaryPath, ServiceName: body.ServiceName, GithubRepo: body.GithubRepo, ArtifactName: body.ArtifactName,
		Provider: provider, Enabled: enabled,
	})
}

// getAppOr404 loads an app by id, writing a 404 response and returning false
// when it does not exist.
func (h *AdminAPIHandler) getAppOr404(c *app.RequestContext, id string) (*store.App, bool) {
	found, err := h.store.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
		return nil, false
	}
	return found, true
}

// scopedAppFilter returns the app ids a request may see in a list: nil for a session,
// a legacy_full token or a scoped token of every app ("*"); otherwise the token's app
// ids (003 FR-004).
func scopedAppFilter(c *app.RequestContext) []string {
	p, ok := auth.PrincipalFrom(c)
	if !ok || p.AllApps() {
		return nil
	}
	ids := make([]string, 0, len(p.AppIDs))
	for _, id := range p.AppIDs {
		if id != "*" {
			ids = append(ids, id)
		}
	}
	return ids
}

// principalAllowsApp reports whether the request's principal may see app id; a scoped
// token gets "not found" for any other app, exactly like for an app that does not exist.
func principalAllowsApp(c *app.RequestContext, id string) bool {
	p, ok := auth.PrincipalFrom(c)
	return !ok || p.AllowsApp(id)
}

func isAdminAPINotFoundError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not found")
}

// validateAdminAPIAppRequest checks an app create/update body and returns one
// field-level error per problem (errors[].field = the JSON name): required fields,
// then the FR-040 formats (binaryPath, serviceName, githubRepo, artifactName) and the
// Q-11 rule that an app must not point at the auto-deploy binary itself.
// minWebhookSecretLength is the shortest webhook secret a client may choose (FR-055).
const minWebhookSecretLength = 32

// provider is the app's effective provider (the request's, or the stored one on an
// update that omits it); it decides how githubRepo (the repo path) is validated.
func validateAdminAPIAppRequest(body adminAPIAppRequest, requireSecret bool, provider string) []httpx.FieldError {
	var errs []httpx.FieldError
	required := func(field, value, message string) {
		if value == "" {
			errs = append(errs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: message})
		}
	}
	required("name", body.Name, "Name is required")
	required("binaryPath", body.BinaryPath, "Binary Path is required")
	required("serviceName", body.ServiceName, "Service Name is required")
	if provider == store.ProviderGitLab {
		required("githubRepo", body.GithubRepo, "GitLab project path is required")
	} else {
		required("githubRepo", body.GithubRepo, "GitHub Repo is required")
	}
	required("artifactName", body.ArtifactName, "Artifact Name is required")
	// FR-055: a secret chosen by the client must have at least minWebhookSecretLength
	// characters; an omitted one is generated by the server (32 random bytes).
	if s := body.webhookSecret(); s != "" && utf8.RuneCountInString(s) < minWebhookSecretLength {
		errs = append(errs, httpx.FieldError{Field: "webhookSecret", Message: "Webhook Secret must be at least 32 characters (leave it empty to have one generated)"})
	}
	if requireSecret {
		required("webhookSecret", body.webhookSecret(), "Webhook Secret is required")
	}
	for _, fe := range deploy.ValidateAppInput(deploy.AppInput{
		Provider:   provider,
		BinaryPath: body.BinaryPath, ServiceName: body.ServiceName, GithubRepo: body.GithubRepo, ArtifactName: body.ArtifactName,
	}) {
		errs = append(errs, httpx.FieldError{Field: fe.Field, Code: httpx.CodeValidationFailed, Message: fe.Message})
	}
	if body.BinaryPath != "" && !hasFieldError(errs, "binaryPath") {
		// No app is marked self-deploy yet (Q-19), so pointing at the manager's own
		// binary is always refused.
		if err := deploy.ValidateBinaryPathNotSelf(body.BinaryPath, deploy.OwnExecutable(), false); err != nil {
			errs = append(errs, httpx.FieldError{Field: "binaryPath", Code: httpx.CodeValidationFailed, Message: err.Error()})
		}
	}
	return errs
}

// validateAdminAPIAppConfig checks the env vars and args of a create request and
// returns field errors (envVars[i].name, args[i], args). Nothing is written before
// this passes.
// validateAdminAPIAppSettings checks the optional per-app deploy settings. provider
// is the app's effective provider: GitLab publishes no release digest, so
// requireDigest=true could never be satisfied and is refused for it.
func validateAdminAPIAppSettings(body adminAPIAppRequest, provider string) []httpx.FieldError {
	var errs []httpx.FieldError
	if provider == store.ProviderGitLab && body.RequireDigest != nil && *body.RequireDigest {
		errs = append(errs, httpx.FieldError{Field: "requireDigest", Code: httpx.CodeValidationFailed,
			Message: "GitLab releases publish no artifact digest; requireDigest must be false for provider gitlab"})
	}
	if body.RunAsUser != nil {
		if err := deploy.ValidateRunAsUser(*body.RunAsUser); err != nil {
			errs = append(errs, httpx.FieldError{Field: "runAsUser", Message: "Run-as user " + err.Error()})
		}
	}
	if body.HealthURL != nil {
		if err := deploy.ValidateHealthURL(*body.HealthURL); err != nil {
			errs = append(errs, httpx.FieldError{Field: "healthUrl", Message: "Health URL " + err.Error()})
		}
	}
	if body.StartupTimeoutSec != nil {
		if v := *body.StartupTimeoutSec; v < store.MinStartupTimeoutSec || v > store.MaxStartupTimeoutSec {
			errs = append(errs, httpx.FieldError{Field: "startupTimeoutSec", Code: httpx.CodeValidationFailed,
				Message: "Startup timeout must be " + strconv.Itoa(store.MinStartupTimeoutSec) + ".." + strconv.Itoa(store.MaxStartupTimeoutSec) + " seconds"})
		}
	}
	if body.SoakSec != nil {
		if v := *body.SoakSec; v < 0 || v > store.MaxSoakSec {
			errs = append(errs, httpx.FieldError{Field: "soakSec", Code: httpx.CodeValidationFailed,
				Message: "Soak must be 0.." + strconv.Itoa(store.MaxSoakSec) + " seconds"})
		}
	}
	return errs
}

// policyFrom merges the request over base (update) or the defaults (create).
func policyFrom(body adminAPIAppRequest, base store.AppPolicy) store.AppPolicy {
	if body.StartupTimeoutSec != nil {
		base.StartupTimeoutSec = *body.StartupTimeoutSec
	}
	if body.SoakSec != nil {
		base.SoakSec = *body.SoakSec
	}
	if body.StagingAppID != nil {
		base.StagingAppID = *body.StagingAppID
	}
	if body.RequireStagingPass != nil {
		base.RequireStagingPass = *body.RequireStagingPass
	}
	return base
}

// stagingPairErrors checks the staging pair of appID (appID is "" for an app being created) in
// the policy the request would leave: a staging app is another existing app that has none of
// its own, and requireStagingPass needs one (FR-057). It only looks when the request mentions
// the pair, so an update of something else never fails on a pair stored earlier.
func (h *AdminAPIHandler) stagingPairErrors(appID string, body adminAPIAppRequest, pol store.AppPolicy) []httpx.FieldError {
	if body.StagingAppID == nil && body.RequireStagingPass == nil {
		return nil
	}
	if pol.RequireStagingPass && pol.StagingAppID == "" {
		return []httpx.FieldError{{Field: "requireStagingPass", Code: httpx.CodeValidationFailed, Message: "requireStagingPass needs a stagingAppId"}}
	}
	if err := h.store.CheckStagingPair(appID, pol.StagingAppID); err != nil {
		return []httpx.FieldError{{Field: "stagingAppId", Code: httpx.CodeValidationFailed,
			Message: "The staging app must be another existing app that has no staging app itself"}}
	}
	return nil
}

// defaultPolicy is the policy of a new app: the v1.18.0 behavior (30 s gate, no soak).
var defaultPolicy = store.AppPolicy{StartupTimeoutSec: 30}

// settingsFrom merges the request over base (update) or the defaults (create).
func settingsFrom(body adminAPIAppRequest, base store.AppSettings) store.AppSettings {
	if body.RunAsUser != nil {
		base.RunAsUser = *body.RunAsUser
	}
	if body.Hardening != nil {
		base.Hardening = *body.Hardening
	}
	if body.HealthURL != nil {
		base.HealthURL = *body.HealthURL
	}
	if body.RequireDigest != nil {
		base.RequireDigest = *body.RequireDigest
	}
	return base
}

func validateAdminAPIAppConfig(body adminAPIAppRequest) []httpx.FieldError {
	var errs []httpx.FieldError
	add := func(field, msg string) {
		errs = append(errs, httpx.FieldError{Field: field, Code: httpx.CodeValidationFailed, Message: msg})
	}
	seen := map[string]bool{}
	for i, v := range body.EnvVars {
		if err := store.ValidateEnvVarName(v.Name); err != nil {
			add("envVars["+strconv.Itoa(i)+"].name", err.Error())
			continue
		}
		if seen[v.Name] {
			add("envVars["+strconv.Itoa(i)+"].name", "duplicate environment variable name")
		}
		seen[v.Name] = true
	}
	if len(body.Args) > store.MaxServiceArgs {
		add("args", "too many arguments: "+strconv.Itoa(len(body.Args))+", max "+strconv.Itoa(store.MaxServiceArgs))
	} else {
		for i, a := range body.Args {
			if err := store.ValidateServiceArg(a); err != nil {
				add("args["+strconv.Itoa(i)+"]", err.Error())
			}
		}
	}
	return errs
}

func hasFieldError(errs []httpx.FieldError, field string) bool {
	for _, e := range errs {
		if e.Field == field {
			return true
		}
	}
	return false
}

// publishAppUpserted announces the app after a mutation as GET /apps lists it: with its
// lastDeploy*/lastJob* fields (T089 CR-1: a row without them wiped "Last deploy" and the
// last job status from every tab), never with liveProgress (progress travels on topic jobs).
func (h *AdminAPIHandler) publishAppUpserted(c *app.RequestContext, a store.App, more ...events.Event) {
	if h.events == nil {
		return
	}
	row := appResponse(a)
	if list, err := h.store.ListWithLastDeploy(); err == nil {
		for i := range list {
			if list[i].ID == a.ID {
				list[i].LiveProgress = nil
				row = appWithLastDeployResponse(list[i])
				row.LiveProgress = nil
				break
			}
		}
	} else {
		logHandlerError(c, "load app for app.upserted failed", err)
	}
	h.publish(c, append([]events.Event{events.AppUpserted(a.ID, row)}, more...)...)
}

func appWithLastDeployResponse(app store.AppWithLastDeploy) adminAPIAppResponse {
	resp := appResponse(app.App)
	resp.LastDeployTag = app.LastDeployTag
	resp.LastDeployStatus = app.LastDeployStatus
	resp.LastDeployTime = app.LastDeployTime
	resp.LastJobID = app.LastJobID
	resp.LastJobStatus = app.LastJobStatus
	resp.LastDownloadBytes = app.LastDownloadBytes
	resp.LastDownloadSpeedBPS = app.LastDownloadSpeedBPS
	resp.LiveProgress = progressResponse(app.LiveProgress)
	return resp
}

func appResponse(app store.App) adminAPIAppResponse {
	return adminAPIAppResponse{
		ID:                 app.ID,
		Name:               app.Name,
		BinaryPath:         app.BinaryPath,
		ServiceName:        app.ServiceName,
		GithubRepo:         app.GithubRepo,
		ArtifactName:       app.ArtifactName,
		Provider:           store.NormalizeProvider(app.Provider),
		Enabled:            app.Enabled,
		RunAsUser:          app.RunAsUser,
		Hardening:          app.Hardening,
		HealthURL:          app.HealthURL,
		RequireDigest:      app.RequireDigest,
		StartupTimeoutSec:  app.StartupTimeoutSec,
		SoakSec:            app.SoakSec,
		StagingAppID:       app.StagingAppID,
		RequireStagingPass: app.RequireStagingPass,
		CreatedAt:          app.CreatedAt,
		UpdatedAt:          app.UpdatedAt,
	}
}

func jobResponse(app *store.App, job store.JobRecord, tracker *progress.ProgressTracker) adminAPIJobResponse {
	resp := adminAPIJobResponse{
		ID:                 job.ID,
		AppID:              job.AppID,
		Tag:                job.Tag,
		Status:             job.Status,
		Trigger:            job.Trigger,
		RetryOfJobID:       job.RetryOfJobID,
		ErrorMsg:           job.ErrorMsg,
		DownloadBytes:      job.DownloadBytes,
		DownloadDurationMs: job.DownloadDurationMs,
		DownloadSpeedBPS:   job.DownloadSpeedBPS,
		CreatedAt:          job.CreatedAt,
		UpdatedAt:          job.UpdatedAt,
	}
	if app != nil {
		resp.AppID = app.ID
		resp.AppName = app.Name
		resp.AppEnabled = app.Enabled
		if snapshot, ok := activeSnapshotForHistoryJob(tracker, app.ID, job); ok {
			resp.LiveProgress = progressResponse(snapshot)
		}
	}
	return resp
}

func progressResponse(snapshot *progress.ProgressSnapshot) *adminAPIProgressResponse {
	if snapshot == nil {
		return nil
	}
	return &adminAPIProgressResponse{
		AppID:           snapshot.AppID,
		JobID:           snapshot.JobID,
		Tag:             snapshot.Tag,
		Phase:           snapshot.Phase,
		DownloadedBytes: snapshot.DownloadedBytes,
		TotalBytes:      snapshot.TotalBytes,
		SpeedBPS:        snapshot.SpeedBPS,
		Percent:         snapshot.Percent,
		UpdatedAt:       snapshot.UpdatedAt,
	}
}

func cancelJobResponse(result cancel.CancelJobResult) adminAPICancelJobResponse {
	return adminAPICancelJobResponse{
		JobID:         result.JobID,
		AppID:         result.AppID,
		PreviousState: result.PreviousState,
		Status:        result.Status,
		Outcome:       result.Outcome,
		Message:       result.Message,
	}
}

func cancelAppResponse(result cancel.CancelAppResult) adminAPICancelAppResponse {
	resp := adminAPICancelAppResponse{
		AppID:           result.AppID,
		Total:           result.Total,
		Pending:         result.Pending,
		Active:          result.Active,
		Terminal:        result.Terminal,
		Unknown:         result.Unknown,
		PendingCanceled: result.PendingCanceled,
		ActiveSignaled:  result.ActiveSignaled,
		AlreadyTerminal: result.AlreadyTerminal,
	}
	resp.Requested = make([]adminAPICancelJobResponse, 0, len(result.Requested))
	for _, item := range result.Requested {
		resp.Requested = append(resp.Requested, cancelJobResponse(item))
	}
	return resp
}

func (h *AdminAPIHandler) ListAppsHertz(ctx context.Context, c *app.RequestContext) {
	apps, err := h.store.ListWithLastDeploy()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list apps")
		return
	}

	resp := make([]adminAPIAppResponse, 0, len(apps))
	for i := range apps {
		if !principalAllowsApp(c, apps[i].ID) {
			continue // FR-004: a scoped token lists only the apps of its grant
		}
		if h.tracker != nil {
			if snapshot, ok := activeSnapshotForApp(h.tracker, apps[i]); ok {
				apps[i].LiveProgress = snapshot
			}
		}
		resp = append(resp, appWithLastDeployResponse(apps[i]))
	}

	c.JSON(consts.StatusOK, map[string]any{"apps": resp})
}

// CreateAppHertz creates the app with its env vars and args in ONE transaction
// (FR-028). The webhook secret is optional: when the client sends none the server
// generates 32 random bytes (FR-055). Either way the secret is returned in the 201 and
// nowhere else, ever again (FR-076); only its hash is stored.
func (h *AdminAPIHandler) CreateAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	var body adminAPIAppRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}

	provider := store.NormalizeProvider(body.Provider)
	errs := validateAdminAPIAppRequest(body, false, provider)
	errs = append(errs, validateAdminAPIAppConfig(body)...)
	errs = append(errs, validateAdminAPIAppSettings(body, provider)...)
	errs = append(errs, h.stagingPairErrors("", body, policyFrom(body, defaultPolicy))...)
	if len(errs) > 0 {
		writeAdminAPIFieldErrorsHertz(c, errs)
		return
	}

	secret := body.webhookSecret()
	if secret == "" {
		generated, err := store.GenerateWebhookSecret()
		if err != nil {
			logHandlerError(c, "generate webhook secret failed", err)
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error creating app")
			return
		}
		secret = generated
	}
	envVars := make([]store.EnvVar, 0, len(body.EnvVars))
	for _, v := range body.EnvVars {
		envVars = append(envVars, store.EnvVar{Name: v.Name, Value: v.Value})
	}

	app, err := h.store.CreateWithConfig(store.CreateAppInput{
		Name: body.Name, Secret: secret,
		BinaryPath: body.BinaryPath, ServiceName: body.ServiceName, GithubRepo: body.GithubRepo, ArtifactName: body.ArtifactName,
		Provider: provider,
		EnvVars:  envVars, Args: body.Args,
		Settings: createSettings(body, provider),
		Policy:   createPolicy(body),
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidAppInput), errors.Is(err, store.ErrInvalidAppConfig):
			writeAdminAPIValidationErrorHertz(c, []string{"App fields are invalid"})
		case errors.Is(err, store.ErrDuplicateApp):
			// One message for every cause: it must not say WHICH of binary path,
			// service name or secret collided (FR-055).
			writeAdminAPIErrorHertz(c, consts.StatusConflict, "An app with this binary path, service name, or webhook secret already exists")
		default:
			logHandlerError(c, "create app failed", err)
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error creating app")
		}
		return
	}

	auth.AuditRequest(c, auth.EventAppCreated, "", "appId", app.ID, "name", app.Name, "serviceName", app.ServiceName)
	h.publishAppUpserted(c, *app, events.StatsChanged(events.ReasonApp))
	c.JSON(consts.StatusCreated, map[string]any{"status": "created", "app": appResponse(*app), "webhookSecret": secret})
}

// createPolicy is the deploy policy of a new app: the request over the defaults.
func createPolicy(body adminAPIAppRequest) *store.AppPolicy {
	p := policyFrom(body, defaultPolicy)
	return &p
}

// createSettings are the settings of a new app: the request over the defaults.
// Q-14: requireDigest defaults to true for NEW apps — except GitLab apps, whose
// releases publish no digest.
func createSettings(body adminAPIAppRequest, provider string) *store.AppSettings {
	set := settingsFrom(body, store.AppSettings{RequireDigest: provider != store.ProviderGitLab})
	return &set
}

// RotateWebhookSecretHertz replaces the app's webhook secret with 32 fresh random
// bytes and returns it once (FR-055). The previous secret stops working at once.
func (h *AdminAPIHandler) RotateWebhookSecretHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	if _, ok := h.getAppOr404(c, id); !ok {
		return
	}
	secret, err := store.GenerateWebhookSecret()
	if err != nil {
		logHandlerError(c, "generate webhook secret failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error rotating secret")
		return
	}
	if err := h.store.RotateSecret(id, secret); err != nil {
		if isAdminAPINotFoundError(err) {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
			return
		}
		logHandlerError(c, "rotate webhook secret failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error rotating secret")
		return
	}
	auth.AuditRequest(c, auth.EventAppSecretRotated, "", "appId", id)
	// Only updatedAt changes for other tabs: the new secret is in this response alone.
	if rotated, err := h.store.Get(id); err == nil && rotated != nil {
		h.publishAppUpserted(c, *rotated)
	}
	c.JSON(consts.StatusOK, map[string]any{"secret": secret})
}

func (h *AdminAPIHandler) GetAppHertz(ctx context.Context, c *app.RequestContext) {
	app, ok := h.getAppOr404(c, c.Param("id"))
	if !ok {
		return
	}
	c.JSON(consts.StatusOK, map[string]any{"app": appResponse(*app)})
}

func (h *AdminAPIHandler) UpdateAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	id := c.Param("id")
	app, ok := h.getAppOr404(c, id)
	if !ok {
		return
	}

	var body adminAPIAppRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}

	provider := store.NormalizeProvider(app.Provider) // an omitted provider keeps the stored one
	if body.Provider != "" {
		provider = body.Provider
	}
	currentPolicy := store.AppPolicy{StartupTimeoutSec: app.StartupTimeoutSec, SoakSec: app.SoakSec, StagingAppID: app.StagingAppID, RequireStagingPass: app.RequireStagingPass}
	errs := validateAdminAPIAppRequest(body, false, provider)
	errs = append(errs, validateAdminAPIAppSettings(body, provider)...)
	errs = append(errs, h.stagingPairErrors(id, body, policyFrom(body, currentPolicy))...)
	if len(errs) > 0 {
		writeAdminAPIFieldErrorsHertz(c, errs)
		return
	}

	enabled := app.Enabled
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	if err := h.updateApp(id, body, provider, enabled); err != nil {
		if errors.Is(err, store.ErrInvalidAppInput) {
			writeAdminAPIValidationErrorHertz(c, []string{"App fields are invalid"})
			return
		}
		if errors.Is(err, store.ErrDuplicateApp) {
			writeAdminAPIErrorHertz(c, consts.StatusConflict, "An app with this binary path, service name, or webhook secret already exists")
			return
		}
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error updating app")
		return
	}

	current := store.AppSettings{RunAsUser: app.RunAsUser, Hardening: app.Hardening, HealthURL: app.HealthURL, RequireDigest: app.RequireDigest}
	if provider == store.ProviderGitLab {
		// An app switched to GitLab cannot keep requiring a digest GitLab never publishes.
		current.RequireDigest = false
	}
	if err := h.store.UpdateSettings(id, settingsFrom(body, current)); err != nil {
		logHandlerError(c, "update app settings failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error updating app")
		return
	}
	if body.StartupTimeoutSec != nil || body.SoakSec != nil || body.StagingAppID != nil || body.RequireStagingPass != nil {
		if err := h.store.UpdatePolicy(id, policyFrom(body, currentPolicy)); err != nil {
			logHandlerError(c, "update app policy failed", err)
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Internal error updating app")
			return
		}
	}

	updated, err := h.store.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load updated app")
		return
	}
	auth.AuditRequest(c, auth.EventAppUpdated, "", "appId", id, "fields", changedAppFields(app, updated))
	h.publishAppUpserted(c, *updated)
	c.JSON(consts.StatusOK, map[string]any{"status": "updated", "app": appResponse(*updated)})
}

// changedAppFields lists the names (never the values) of the app fields an update changed,
// for the app.updated audit row (003 FR-018).
func changedAppFields(before, after *store.App) string {
	var out []string
	add := func(name string, changed bool) {
		if changed {
			out = append(out, name)
		}
	}
	add("name", before.Name != after.Name)
	add("binaryPath", before.BinaryPath != after.BinaryPath)
	add("serviceName", before.ServiceName != after.ServiceName)
	add("githubRepo", before.GithubRepo != after.GithubRepo)
	add("provider", store.NormalizeProvider(before.Provider) != store.NormalizeProvider(after.Provider))
	add("artifactName", before.ArtifactName != after.ArtifactName)
	add("enabled", before.Enabled != after.Enabled)
	add("webhookSecret", before.WebhookSecretHash != after.WebhookSecretHash)
	add("runAsUser", before.RunAsUser != after.RunAsUser)
	add("hardening", before.Hardening != after.Hardening)
	add("healthUrl", before.HealthURL != after.HealthURL)
	add("requireDigest", before.RequireDigest != after.RequireDigest)
	add("startupTimeoutSec", before.StartupTimeoutSec != after.StartupTimeoutSec)
	add("soakSec", before.SoakSec != after.SoakSec)
	add("stagingAppId", before.StagingAppID != after.StagingAppID)
	add("requireStagingPass", before.RequireStagingPass != after.RequireStagingPass)
	return strings.Join(out, ",")
}

// DeleteAppHertz removes the app with its env vars, args and jobs in ONE
// transaction (B14, FR-035). ?removeUnitFile=true (Q-10, default false) also removes
// the unit file auto-deploy generated for it; a hand-written unit file is never
// removed, and a failure to remove the unit does not undo the deletion.
func (h *AdminAPIHandler) DeleteAppHertz(ctx context.Context, c *app.RequestContext) {
	id := c.Param("id")
	removeUnitFile := false
	if raw := string(c.Query("removeUnitFile")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeAdminAPIValidationErrorHertz(c, []string{"removeUnitFile must be true or false"})
			return
		}
		removeUnitFile = v
	}
	// The service name must be read before the row is gone.
	serviceName := ""
	if removeUnitFile {
		if existing, err := h.store.Get(id); err == nil && existing != nil {
			serviceName = existing.ServiceName
		}
	}

	auth.AuditAttempt(c, auth.EventAppDeleted, "removeUnitFile", removeUnitFile) // FR-018: before the change
	if err := h.store.Delete(id); err != nil {
		if errors.Is(err, store.ErrActiveDeployExists) {
			writeAdminAPIErrorHertz(c, consts.StatusConflict, "Cannot delete app with active deploy")
			return
		}
		if isAdminAPINotFoundError(err) {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
			return
		}
		logHandlerError(c, "delete app failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to delete app")
		return
	}

	message := "App deleted successfully"
	if removeUnitFile && serviceName != "" {
		removed, err := deploy.RemoveServiceUnit(serviceName)
		switch {
		case err != nil:
			logHandlerError(c, "remove unit file after app delete failed", err)
			message += "; the unit file could not be removed"
		case removed:
			message += "; unit file removed"
		}
	}
	auth.AuditRequest(c, auth.EventAppDeleted, "", "appId", id)
	h.publish(c, events.AppDeleted(id), events.StatsChanged(events.ReasonApp))
	c.JSON(consts.StatusOK, adminAPIStatusResponse{Status: "deleted", Message: message})
}

func (h *AdminAPIHandler) ToggleAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	id := c.Param("id")
	app, ok := h.getAppOr404(c, id)
	if !ok {
		return
	}

	enabled := !app.Enabled
	if c.Request.Body() != nil && c.Request.Header.ContentLength() > 0 {
		var body adminAPIToggleRequest
		if !decodeAdminAPIJSONHertz(c, &body) {
			return
		}
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
	}

	if err := h.store.SetEnabled(id, enabled); err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to update app status")
		return
	}
	if !enabled {
		// 003 NC-20 (FR-062): the app's pending jobs end canceled/app_disabled now (the
		// scheduler would also end them on its next pass).
		if _, err := h.queue.CancelPendingOfDisabledApp(id); err != nil {
			logHandlerError(c, "end pending jobs of a disabled app failed", err)
		}
	}
	updated, err := h.store.Get(id)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load updated app")
		return
	}
	h.publishAppUpserted(c, *updated)
	c.JSON(consts.StatusOK, map[string]any{"status": "updated", "app": appResponse(*updated)})
}

// SetPreflight enables POST /apps/{id}/deploy?dryRun=true (003 I, FR-047).
func (h *AdminAPIHandler) SetPreflight(p *ops.Preflight) { h.preflight = p }

func (h *AdminAPIHandler) ManualDeployAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}
	switch string(c.Query("dryRun")) {
	case "", "false":
	case "true":
		// A dry run changes nothing, so Idempotency-Key does not apply to it.
		h.preflightDeploy(ctx, c)
		return
	default:
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: "dryRun", Code: httpx.CodeValidationFailed, Message: "dryRun must be true or false"})
		return
	}
	key, ok := httpx.IdempotencyKey(c)
	if !ok {
		writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed",
			httpx.FieldError{Field: httpx.IdempotencyHeader, Code: httpx.CodeValidationFailed, Message: "Idempotency-Key must be 1-128 characters of A-Z a-z 0-9 . _ : -"})
		return
	}
	if key != "" && h.idem != nil {
		// 003 FR-029a: per credential (session user or API token).
		httpx.RunIdempotent(c, h.idem, idempotencyScope(c), key, "POST /admin/api/v1/apps/:id/deploy",
			func(status int, code, msg string, retryable bool) {
				httpx.WriteErrorWith(c, status, code, msg, httpx.ErrorExtras{Retryable: &retryable})
			},
			func() { h.manualDeploy(c) })
		return
	}
	h.manualDeploy(c)
}

// preflightDeploy answers whether a deploy of the tag would pass (200, ok=false when it would
// not) and queues nothing. It is audited as deploy.preflight.
func (h *AdminAPIHandler) preflightDeploy(ctx context.Context, c *app.RequestContext) {
	auth.SetAuditEvent(c, auth.EventDeployPreflight)
	if h.preflight == nil {
		writeAdminAPIErrorHertz(c, consts.StatusNotImplemented, "Preflight is not available")
		return
	}
	id := c.Param("id")
	if _, ok := h.getAppOr404(c, id); !ok {
		return
	}
	// Strict: a dry run is a new contract, so an unknown field is a mistake of the caller.
	var body adminAPIDeployRequest
	dec := json.NewDecoder(bytes.NewReader(c.Request.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidJSON, "Invalid JSON body")
		return
	}
	res, err := h.preflight.Run(ctx, id, body.Tag)
	if err != nil {
		h.writeDeployError(c, err, "", "", "preflight failed", "Failed to run the preflight")
		return
	}
	auth.AuditRequest(c, auth.EventDeployPreflight, "", "appId", id, "tag", body.Tag, "ok", res.OK)
	c.JSON(consts.StatusOK, res)
}

// idempotencyScope is the credential namespace of Idempotency-Key.
func idempotencyScope(c *app.RequestContext) string {
	if p, ok := auth.PrincipalFrom(c); ok {
		if p.Kind == auth.KindToken {
			return "token:" + p.TokenID
		}
		return "session:" + p.UserID
	}
	return "anonymous"
}

func (h *AdminAPIHandler) manualDeploy(c *app.RequestContext) {
	id := c.Param("id")
	app, ok := h.getAppOr404(c, id)
	if !ok {
		return
	}
	// A disabled app is refused before the body is read (v1.18.0 order); ops.Deploy
	// enforces the same rule for the other callers (CLI, MCP).
	if !app.Enabled {
		h.writeDeployError(c, ops.ErrAppDisabled, "Cannot deploy disabled app", "", "", "")
		return
	}

	var body adminAPIDeployRequest
	if !decodeAdminAPIJSONHertz(c, &body) {
		return
	}

	jobID, err := h.deploy.Manual(id, body.Tag)
	if err != nil {
		h.writeDeployError(c, err, "Cannot deploy disabled app", "Deploy already queued for this tag", "queue manual deploy failed", "Failed to queue deploy")
		return
	}

	auth.AuditRequest(c, auth.EventDeployManual, "", "appId", c.Param("id"), "tag", body.Tag, "jobId", jobID)
	// 003 FR-023: the 202 names the job and where to read / wait for it (additive).
	c.JSON(consts.StatusAccepted, map[string]string{
		"status":    "queued",
		"tag":       body.Tag,
		"jobId":     jobID,
		"statusUrl": adminJobURL(jobID),
		"waitUrl":   adminJobURL(jobID) + "/wait",
	})
}

// writeDeployError maps the failure of an enqueue (ops.Deploy) to its HTTP answer.
func (h *AdminAPIHandler) writeDeployError(c *app.RequestContext, err error, disabledMsg, duplicateMsg, logMsg, failMsg string) {
	var ve *ops.ValidationError
	switch {
	case errors.Is(err, ops.ErrNotFound):
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
	case errors.Is(err, ops.ErrAppDisabled):
		writeAdminAPIErrorHertz(c, consts.StatusBadRequest, disabledMsg)
	case errors.As(err, &ve):
		msgs := make([]string, 0, len(ve.Fields))
		for _, f := range ve.Fields {
			msgs = append(msgs, f.Message)
		}
		writeAdminAPIValidationErrorHertz(c, msgs)
	case errors.Is(err, store.ErrInvalidTag):
		// B15: a malformed tag is the caller's mistake (400 invalid_tag), never a 500,
		// and the validation detail is not echoed back.
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidTag, "Invalid tag")
	case errors.Is(err, ops.ErrStagingNotPassed):
		// 003 FR-057: the app requires the pass of its staging app for this tag.
		writeError(c, consts.StatusConflict, httpx.CodeStagingNotPassed, "This tag has not passed on the staging app")
	case errors.Is(err, store.ErrDuplicate):
		writeDuplicateJob(c, err, duplicateMsg)
	case errors.Is(err, store.ErrQueueFull):
		// 003 NC-21: a retry obeys the per-app pending quota like any enqueue.
		writeAdminAPIErrorHertz(c, consts.StatusServiceUnavailable, "Queue is full")
	default:
		logHandlerError(c, logMsg, err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, failMsg)
	}
}

// adminJobURL is the admin API path of one job (GET /admin/api/v1/jobs/{jobId}).
func adminJobURL(jobID string) string { return "/admin/api/v1/jobs/" + jobID }

// writeDuplicateJob answers 409 duplicate; a *store.DuplicateError adds the job already
// pending or running for the tag as activeJobId (003 FR-023, FR-029b).
func writeDuplicateJob(c *app.RequestContext, err error, msg string) {
	var dup *store.DuplicateError
	x := httpx.ErrorExtras{}
	if errors.As(err, &dup) {
		x.ActiveJobID = dup.ActiveJobID
	}
	httpx.WriteErrorWith(c, consts.StatusConflict, httpx.CodeDuplicate, msg, x)
}

// historyPageDefaults bound the page size the history endpoint will serve.
const (
	historyDefaultPageSize = 20
	historyMaxPageSize     = 100
)

// parseHistoryPaging reads the page/pageSize query params, applying defaults
// and clamping to sane bounds. Returns 1-based page, pageSize, and the SQL
// offset.
func parseHistoryPaging(c *app.RequestContext) (page, pageSize, offset int) {
	page = 1
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 1 {
		page = p
	}
	pageSize = historyDefaultPageSize
	if s, err := strconv.Atoi(c.Query("pageSize")); err == nil && s > 0 {
		pageSize = s
	}
	if pageSize > historyMaxPageSize {
		pageSize = historyMaxPageSize
	}
	offset = (page - 1) * pageSize
	return page, pageSize, offset
}

func (h *AdminAPIHandler) ListHistoryHertz(ctx context.Context, c *app.RequestContext) {
	page, pageSize, offset := parseHistoryPaging(c)

	if appID := c.Query("appId"); appID != "" {
		if !principalAllowsApp(c, appID) {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "App not found")
			return
		}
		app, ok := h.getAppOr404(c, appID)
		if !ok {
			return
		}
		total, err := h.queue.CountHistory(app.ID)
		if err != nil {
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list history")
			return
		}
		jobs, err := h.queue.ListHistoryPaged(app.ID, pageSize, offset)
		if err != nil {
			writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list history")
			return
		}
		history := h.jobResponses(app, jobs)
		redactJobs(h.secrets, history)
		c.JSON(consts.StatusOK, map[string]any{
			"app":      appResponse(*app),
			"history":  history,
			"total":    total,
			"page":     page,
			"pageSize": pageSize,
		})
		return
	}

	apps, err := h.store.List()
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list apps")
		return
	}
	appsByID := make(map[string]*store.App, len(apps))
	for i := range apps {
		appsByID[apps[i].ID] = &apps[i]
	}

	visible := scopedAppFilter(c) // nil: every app
	total, err := h.queue.CountHistoryForApps(visible)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list history")
		return
	}
	jobs, err := h.queue.ListHistoryPagedForApps(visible, pageSize, offset)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to list history")
		return
	}
	history := make([]adminAPIJobResponse, 0, len(jobs))
	for _, job := range jobs {
		history = append(history, jobResponse(appsByID[job.AppID], job, h.tracker))
	}
	redactJobs(h.secrets, history)
	c.JSON(consts.StatusOK, map[string]any{
		"history":  history,
		"total":    total,
		"page":     page,
		"pageSize": pageSize,
	})
}

func (h *AdminAPIHandler) RetryHistoryJobHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	jobID := c.Param("id")
	appID, retryJobID, err := h.deploy.Retry(jobID)
	if err != nil {
		if errors.Is(err, ops.ErrNotFound) && appID == "" {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
			return
		}
		h.writeDeployError(c, err, "Cannot retry disabled app", "Deploy already pending for this tag", "create retry job failed", "Failed to create retry job")
		return
	}

	auth.AuditRequest(c, auth.EventDeployRetry, "", "appId", appID, "retryJobId", retryJobID, "retryOf", c.Param("id"))
	c.JSON(consts.StatusAccepted, map[string]string{"status": "queued", "jobId": retryJobID})
}

func (h *AdminAPIHandler) CancelJobHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	result, err := h.cancel.RequestJobCancel(c.Param("job_id"))
	if err != nil {
		logHandlerError(c, "request job cancel failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to request cancel")
		return
	}
	auth.AuditRequest(c, auth.EventDeployCancel, "", "jobId", c.Param("job_id"), "outcome", string(result.Outcome))
	c.JSON(consts.StatusOK, map[string]any{"status": "ok", "result": cancelJobResponse(result)})
}

func (h *AdminAPIHandler) CancelAppHertz(ctx context.Context, c *app.RequestContext) {
	if !requireAdminAPIJSONRequestHertz(c) {
		return
	}

	appID := c.Param("app_id")
	if _, ok := h.getAppOr404(c, appID); !ok {
		return
	}
	result, err := h.cancel.RequestAppCancel(appID)
	if err != nil {
		logHandlerError(c, "request app cancel failed", err)
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to request cancel")
		return
	}
	auth.AuditRequest(c, auth.EventDeployCancel, "", "appId", appID)
	c.JSON(consts.StatusOK, map[string]any{"status": "ok", "result": cancelAppResponse(result)})
}

func (h *AdminAPIHandler) NotFoundHertz(ctx context.Context, c *app.RequestContext) {
	writeError(c, consts.StatusNotFound, httpx.CodeNotFound, "Not found")
}

// logHandlerError records an internal failure with the request ID so the operator can
// correlate it with the generic error the client received.
func logHandlerError(c *app.RequestContext, what string, err error) {
	slog.Error(what, "err", err, "request_id", httpx.FromContext(c))
}

func requireAdminAPIJSONRequestHertz(c *app.RequestContext) bool {
	contentType := string(c.GetHeader("Content-Type"))
	if strings.HasPrefix(contentType, "application/json") {
		return true
	}
	writeAdminAPIErrorHertz(c, consts.StatusUnsupportedMediaType, "Content-Type must be application/json")
	return false
}

func decodeAdminAPIJSONHertz(c *app.RequestContext, dst any) bool {
	if err := c.BindJSON(dst); err != nil {
		writeError(c, consts.StatusBadRequest, httpx.CodeInvalidJSON, "Invalid JSON body")
		return false
	}
	return true
}

// writeError writes the contract error envelope. msg must be a safe, fixed message:
// never the text of an internal error (FR-022); log the detail with the request ID
// instead (TestNoRawErrorInResponses enforces this on the whole package).
func writeError(c *app.RequestContext, status int, code, msg string, fields ...httpx.FieldError) {
	httpx.WriteError(c, status, code, msg, fields...)
}

// codeForStatus is the default contract code of an HTTP status.
func codeForStatus(status int) string {
	switch status {
	case consts.StatusBadRequest:
		return httpx.CodeValidationFailed
	case consts.StatusUnauthorized:
		return httpx.CodeUnauthorized
	case consts.StatusForbidden:
		return httpx.CodeForbidden
	case consts.StatusNotFound:
		return httpx.CodeNotFound
	case consts.StatusMethodNotAllowed:
		return httpx.CodeMethodNotAllowed
	case consts.StatusConflict:
		return httpx.CodeDuplicate
	case consts.StatusRequestEntityTooLarge:
		return httpx.CodePayloadTooLarge
	case consts.StatusUnsupportedMediaType:
		return httpx.CodeUnsupportedMediaType
	case consts.StatusTooManyRequests:
		return httpx.CodeRateLimited
	case consts.StatusBadGateway:
		return httpx.CodeUpstreamError
	case consts.StatusServiceUnavailable:
		return httpx.CodeQueueFull
	}
	return httpx.CodeInternalError
}

func writeAdminAPIErrorHertz(c *app.RequestContext, status int, msg string) {
	writeError(c, status, codeForStatus(status), msg)
}

// writeAdminAPIFieldErrorsHertz answers 400 validation_failed with field-level
// entries (errors[].field names the invalid JSON field).
func writeAdminAPIFieldErrorsHertz(c *app.RequestContext, fields []httpx.FieldError) {
	writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fields...)
}

// writeAdminAPIValidationErrorHertz answers 400 validation_failed; each message
// becomes one entry of errors[].
func writeAdminAPIValidationErrorHertz(c *app.RequestContext, errs []string) {
	fields := make([]httpx.FieldError, 0, len(errs))
	for _, e := range errs {
		fields = append(fields, httpx.FieldError{Code: httpx.CodeValidationFailed, Message: e})
	}
	writeError(c, consts.StatusBadRequest, httpx.CodeValidationFailed, "Validation failed", fields...)
}

// JobLogsHertz returns the service logs captured for a job when its deploy
// completed (used to review why a deploy failed its health check).
func (h *AdminAPIHandler) JobLogsHertz(ctx context.Context, c *app.RequestContext) {
	jobID := c.Param("job_id")
	// NC-11: the job must exist and belong to an app the principal may see (a scoped
	// token of another app gets the same 404 as an unknown job).
	job, err := h.queue.GetJob(jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
			return
		}
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load job logs")
		return
	}
	if !principalAllowsApp(c, job.AppID) {
		writeAdminAPIErrorHertz(c, consts.StatusNotFound, "Job not found")
		return
	}
	logText, err := h.queue.GetJobLog(jobID)
	if err != nil {
		writeAdminAPIErrorHertz(c, consts.StatusInternalServerError, "Failed to load job logs")
		return
	}
	truncated := store.IsTruncatedJobLog(logText)
	logText = redactorFor(h.secrets, job.AppID).Redact(logText) // 003 FR-016: a job log is the app's journal
	c.JSON(consts.StatusOK, map[string]any{"log": logText, "truncated": truncated})
}

func RegisterAdminAPIRoutesHertz(h *server.Hertz, handler *AdminAPIHandler, auth app.HandlerFunc) {
	api := h.Group("/admin/api/v1", auth)
	api.GET("/apps", handler.ListAppsHertz)
	api.GET("/stats", handler.GetStatsHertz)
	api.POST("/apps", handler.CreateAppHertz)
	api.GET("/apps/:id", handler.GetAppHertz)
	api.PUT("/apps/:id", handler.UpdateAppHertz)
	api.DELETE("/apps/:id", handler.DeleteAppHertz)
	api.POST("/apps/:id/toggle", handler.ToggleAppHertz)
	api.POST("/apps/:id/webhook-secret/rotate", handler.RotateWebhookSecretHertz)
	api.POST("/apps/:id/deploy", handler.ManualDeployAppHertz)
	api.POST("/apps/:id/rollback", handler.RollbackAppHertz)     // 003 FR-044
	api.POST("/apps/:id/config/apply", handler.ApplyConfigHertz) // 003 FR-049
	api.GET("/apps/:id/diagnose", handler.DiagnoseAppHertz)      // 003 FR-040
	api.POST("/feedback", handler.SubmitFeedbackHertz)           // 003 FR-060
	api.GET("/history", handler.ListHistoryHertz)
	api.POST("/history/:id/retry", handler.RetryHistoryJobHertz)
	api.POST("/jobs/:job_id/cancel", handler.CancelJobHertz)
	api.GET("/jobs/:job_id/logs", handler.JobLogsHertz)
	api.POST("/apps/:app_id/cancel", handler.CancelAppHertz)

	// Anything else under the API prefix is a JSON 404 (code not_found), never the SPA
	// HTML. The bare /admin/api prefix is the pre-v1 alias namespace (Q-7).
	notFound := handler.NotFoundHertz
	for _, prefix := range []string{"/admin/api/v1", "/admin/api"} {
		h.GET(prefix, auth, notFound)
		h.POST(prefix, auth, notFound)
		h.PUT(prefix, auth, notFound)
		h.PATCH(prefix, auth, notFound)
		h.DELETE(prefix, auth, notFound)
		h.GET(prefix+"/*path", auth, notFound)
		h.POST(prefix+"/*path", auth, notFound)
		h.PUT(prefix+"/*path", auth, notFound)
		h.PATCH(prefix+"/*path", auth, notFound)
		h.DELETE(prefix+"/*path", auth, notFound)
	}
}

// isActiveDeployStatus reports whether a job status still has a live tracker entry.
func isActiveDeployStatus(status string) bool {
	return status == "pending" || status == "in_progress" || status == "cancel_requested"
}

func activeSnapshotForApp(tracker *progress.ProgressTracker, app store.AppWithLastDeploy) (*progress.ProgressSnapshot, bool) {
	if tracker == nil || !isActiveDeployStatus(app.LastDeployStatus) || app.LastJobID == "" {
		return nil, false
	}
	snapshot, ok := tracker.Snapshot(app.ID)
	if !ok || snapshot.JobID != app.LastJobID {
		return nil, false
	}
	return snapshot, true
}

func activeSnapshotForHistoryJob(tracker *progress.ProgressTracker, appID string, job store.JobRecord) (*progress.ProgressSnapshot, bool) {
	if tracker == nil || !isActiveDeployStatus(job.Status) {
		return nil, false
	}
	snapshot, ok := tracker.Snapshot(appID)
	if !ok || snapshot.JobID != job.ID {
		return nil, false
	}
	return snapshot, true
}
