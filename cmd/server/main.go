package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof/* on the DefaultServeMux
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/izzamoe/auto-deploy/internal/admin"
	"github.com/izzamoe/auto-deploy/internal/admission"
	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/changelog"
	"github.com/izzamoe/auto-deploy/internal/config"
	"github.com/izzamoe/auto-deploy/internal/coordinator"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/download"
	"github.com/izzamoe/auto-deploy/internal/events"
	"github.com/izzamoe/auto-deploy/internal/github"
	"github.com/izzamoe/auto-deploy/internal/gitlab"
	"github.com/izzamoe/auto-deploy/internal/llmstxt"
	"github.com/izzamoe/auto-deploy/internal/mcp"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
	"github.com/izzamoe/auto-deploy/internal/vcs"
	"github.com/izzamoe/auto-deploy/internal/webhook"
)

func main() {
	// Subcommands run and exit before the server boots: "version", "upgrade"/"update"
	// (re-run the install script to replace this binary in place). Any other argument
	// is a usage error and never starts the server (NC-36).
	if handled, code := dispatchArgs(os.Args[1:], os.Stdout); handled {
		os.Exit(code)
	}

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	// Optional profiling endpoint. Off unless PPROF_ADDR is set; bind to a
	// loopback address (e.g. "localhost:6060") so it is never exposed publicly.
	if pprofAddr := os.Getenv("PPROF_ADDR"); pprofAddr != "" {
		// FR-056: refuse to start rather than expose unauthenticated profiling.
		if err := config.ValidatePprofAddr(pprofAddr); err != nil {
			slog.Error("invalid PPROF_ADDR; refusing to start", "err", err)
			os.Exit(1)
		}
		go func() {
			slog.Info("pprof listening", "addr", pprofAddr)
			srv := &http.Server{Addr: pprofAddr, ReadHeaderTimeout: 5 * time.Second}
			if err := srv.ListenAndServe(); err != nil {
				slog.Error("pprof server error", "err", err)
			}
		}()
	}
	hertzLogger, err := admin.NewZapLogger()
	if err != nil {
		slog.Error("zap logger init failed", "err", err)
		os.Exit(1)
	}
	hlog.SetLogger(hertzLogger)
	serviceCfg, err := config.LoadServiceConfigForStart() // T089 CR-9: a bad SERVICE_WATCH_INTERVAL does not stop the start
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	db, err := sql.Open("sqlite", serviceCfg.QueueDBPath)
	if err != nil {
		slog.Error("db open failed", "err", err)
		os.Exit(1)
	}
	db.SetMaxOpenConns(1)
	q, err := store.NewDeployQueue(db, serviceCfg.QueueMax)
	if err != nil {
		slog.Error("queue init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	if err := q.Migrate(); err != nil {
		slog.Error("queue migrate failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	defer q.Close()
	appStore, err := store.NewAppStore(db)
	if err != nil {
		slog.Error("app store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// AppStore.Delete removes deploy_jobs rows directly; keep the queue's
	// IsDuplicate cache coherent with that out-of-band write.
	appStore.SetJobsDeletedHook(q.InvalidateActiveJobsCache)
	adminUsers, err := store.NewAdminUserStore(db)
	if err != nil {
		slog.Error("admin user store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// Versioned, expand-only schema migrations. They ALTER apps/admin_users/
	// deploy_jobs, so they run after the stores (and q.Migrate) created those tables.
	if err := store.Migrate(db); err != nil {
		slog.Error("schema migrate failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// 003 R-D1: every audit event is also a row of audit_log (append-only); a mutation is
	// refused while the audit log cannot be written (FR-022).
	auditStore, err := store.NewAuditStore(db)
	if err != nil {
		slog.Error("audit store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	auth.SetAuditSink(auditStore)
	// First start: create the admin account with a random one-time password in an
	// owner-only file next to the database (Q-3). Only the path is logged.
	if created, passwordPath, err := adminUsers.EnsureInitialAdmin(filepath.Dir(serviceCfg.QueueDBPath)); err != nil {
		slog.Error("initial admin account setup failed", "err", err)
		db.Close()
		os.Exit(1)
	} else if created {
		slog.Warn("created the initial admin account: read its one-time password from the file, sign in, and change it (the file is deleted after the change)",
			"username", store.InitialAdminUsername, "password_file", passwordPath)
	}
	warnRetiredEnv()
	// FR-044/FR-144: settle a self-deploy first (the new process finding its pending
	// file means the new binary started), then fail whatever else a dead process left.
	stateDir := filepath.Dir(serviceCfg.QueueDBPath)
	deploy.ConfigureSelfDeploy(serviceCfg.SelfServiceName, stateDir)
	deploy.ConfigureAppEnvDir(serviceCfg.AppEnvDir) // 003 FR-014: EnvironmentFile= of generated units
	if _, err := deploy.RecoverSelfDeploy(stateDir, queueSelfDeployResolver{q}); err != nil {
		slog.Warn("self-deploy recovery", "err", err)
	}
	if err := q.RecoverStale(); err != nil {
		slog.Warn("stale recovery", "err", err)
	}
	if _, err := appStore.BootstrapIfEmpty(config.LoadLegacyBootstrapConfig()); err != nil {
		slog.Error("bootstrap failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// FR-044: an interrupted deploy leaves a missing binary or a transaction marker.
	if apps, err := appStore.List(); err == nil {
		paths := make([]string, 0, len(apps))
		for _, a := range apps {
			paths = append(paths, a.BinaryPath)
		}
		deploy.RecoverInterrupted(paths)
	}
	// FR-040 backstop: from here on the store itself refuses an app whose binaryPath,
	// serviceName, githubRepo (repo path), artifactName or provider is unsafe (the API
	// validates first). It is installed AFTER the legacy bootstrap above so an existing
	// single-app install keeps starting.
	appStore.SetInputValidator(func(provider, binaryPath, serviceName, githubRepo, artifactName string) error {
		if errs := deploy.ValidateAppInput(deploy.AppInput{Provider: provider, BinaryPath: binaryPath, ServiceName: serviceName, GithubRepo: githubRepo, ArtifactName: artifactName}); len(errs) > 0 {
			return fmt.Errorf("%s: %s", errs[0].Field, errs[0].Message)
		}
		return nil
	})
	admissionSvc := admission.NewAdmissionService(appStore, q)
	tracker := progress.NewProgressTracker()
	dlClient := download.NewDownloadClient(serviceCfg.DownloadDNS)
	adminEventHub := admin.NewAdminEventHub(tracker)
	tracker.SetProgressSink(adminEventHub)
	cancelService := cancel.NewCancelService(q)
	cancelService.SetEventSink(adminEventHub)
	// Protocol-3 job and app sources (specs/002 T041): every committed job transition.
	adminEventHub.SetAppStore(appStore)
	adminEventHub.SetDeployQueue(q) // topic summary = the apps/active fields of GET /stats (T042)
	// Topic service: one shared `systemctl is-active` round per interval while subscribed (Q-3=A).
	adminEventHub.SetServiceWatchOptions(deploy.ServiceWatcherOptions{Interval: serviceCfg.ServiceWatchInterval})
	// Topic logs:system: one shared `journalctl -f -o json` while subscribed (Q-5=A).
	adminEventHub.SetSystemLogUnit(serviceCfg.SelfServiceName)
	q.SetJobObserver(adminEventHub)
	// 003 FR-026: job waits are woken by the job observer (no DB polling, R-A3).
	jobWaiter := ops.NewJobWaiter(q, ops.WaitOptions{
		MaxHold:       serviceCfg.JobWaitMaxHold,
		PerCredential: serviceCfg.JobWaitPerCredential,
		Global:        serviceCfg.JobWaitGlobal,
	})
	q.AddJobObserver(jobWaiter)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	githubClient := github.NewClient(serviceCfg.GitHubToken)
	deploy.SetArtifactWait(serviceCfg.ArtifactWait) // ARTIFACT_WAIT_SEC (003 FR-067, Q20)
	// specs/003 (PR #4): a GitLab app resolves its artifact through the GitLab Releases API;
	// the resolver routes every deploy (and digest lookup) by the app's provider.
	gitlabClient := gitlab.NewClient(serviceCfg.GitLabToken, serviceCfg.GitLabBaseURL)
	artifactResolver := &vcs.Resolver{GitHub: githubClient, GitLab: gitlabClient}
	gitlabConfigStore, err := store.NewGitLabConfigStore(db)
	if err != nil {
		slog.Error("gitlab config store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// The GitLab settings saved in the admin UI are applied BEFORE the coordinator starts
	// (as for GitHub, 003 NC-25), so a GitLab job left pending by the previous process is
	// not deployed with the GITLAB_TOKEN/GITLAB_BASE_URL fallback.
	gitlabConfigHandler := admin.NewGitLabConfigHandler(gitlabConfigStore, gitlabClient, serviceCfg.GitLabToken, serviceCfg.GitLabBaseURL)
	if err := gitlabConfigHandler.Reload(); err != nil {
		slog.Warn("gitlab config reload failed", "err", err)
	}
	githubConfigStore, err := store.NewGitHubConfigStore(db)
	if err != nil {
		slog.Error("github config store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	// 003 FR-045: the validated binaries of the last N releases of each app stay on the data disk,
	// so a rollback works without GitHub. Filled by the coordinator after a successful deploy.
	releaseCacheStore, err := store.NewReleaseCacheStore(db)
	if err != nil {
		slog.Error("release cache store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	releaseCache := deploy.NewReleaseCache(deploy.ReleaseCacheConfig{
		Dir:       filepath.Join(filepath.Dir(serviceCfg.QueueDBPath), "releases"),
		PerApp:    serviceCfg.ReleaseCachePerApp,
		Store:     releaseCacheStore,
		Installed: q.InstalledTag,
	})
	var configApply *ops.ConfigApply // 003 K (FR-049): built below, once the env stores exist
	coord, githubConfigHandler := startDeployPipeline(ctx, deployWiring{
		Apps: appStore, Queue: q, Tracker: tracker,
		Runner: func(app *store.App, jobID, tag string) (store.DownloadSummary, error) {
			// 003 FR-067: the trigger decides whether a missing asset is waited for.
			runCtx := ctx
			if job, err := q.GetJob(jobID); err == nil && job != nil {
				if job.Trigger == "config" && configApply != nil {
					// 003 FR-049: an atomic env/args apply: no download, no new binary.
					return configApply.Run(ctx, app, jobID, tag, tracker)
				}
				runCtx = deploy.WithTrigger(ctx, job.Trigger)
				if job.Trigger == "rollback" {
					// 003 FR-044/FR-045: from the cache when it still matches, else downloaded and
					// held to the digest recorded when the release was deployed.
					recorded, _, _ := q.SucceededRelease(app.ID, tag)
					runCtx = deploy.WithRollbackSource(runCtx, deploy.RollbackSource{Cache: releaseCache, ExpectedSHA256: recorded})
				}
			}
			return deploy.DeployArtifactContext(runCtx, app, jobID, tag, tracker, dlClient, cancelService, artifactResolver)
		},
		GitHub: githubClient, GitHubConfig: githubConfigStore, EnvGitHubToken: serviceCfg.GitHubToken,
		Configure: func(c *coordinator.Coordinator) {
			c.SetLogCapturer(deploy.CaptureServiceLogsSince)
			c.SetEventSink(adminEventHub) // job_status after every terminal MarkDone (events-ws.md 3.4)
			c.SetReleaseCache(releaseCache)
		},
	})
	telegramConfigStore, err := store.NewTelegramConfigStore(db)
	if err != nil {
		slog.Error("telegram config store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	telegramSessionPath := filepath.Join(filepath.Dir(serviceCfg.QueueDBPath), "telegram-session.json")
	telegramHandler := admin.NewTelegramConfigHandler(ctx, telegramConfigStore, telegramSessionPath, coord)
	if err := telegramHandler.Reload(); err != nil {
		slog.Warn("telegram config reload failed", "err", err)
	}
	adminAPIHandler := admin.NewAdminAPIHandler(appStore, q, tracker, cancelService)
	// Sessions (FR-003..FR-006): persistent signing key, server-side session rows,
	// token_version revocation. Tokens: hashed API tokens for automation (FR-014).
	sessionKey, regenerated, err := auth.LoadOrCreateKey(serviceCfg.SessionKeyPath)
	if err != nil {
		slog.Error("session key init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	if regenerated {
		slog.Warn("session key was missing or corrupt and has been regenerated; every existing session is invalid", "path", serviceCfg.SessionKeyPath)
	}
	adminSessions, err := store.NewAdminSessionStore(db)
	if err != nil {
		slog.Error("admin session store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	go cleanSessions(ctx, adminSessions)
	go sweepAudit(ctx, auditStore, serviceCfg.AuditRetentionDays) // 003 FR-020
	apiTokens, err := store.NewAPITokenStore(db)
	if err != nil {
		slog.Error("api token store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	sessionMgr, err := auth.NewManager(auth.SessionConfig{Key: sessionKey, Secure: serviceCfg.CookieSecure}, adminUsers, adminSessions)
	if err != nil {
		slog.Error("session manager init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	adminEventHub.SetSessionChecker(sessionMgr) // 4401 when a socket's session ends (B12, FR-025)
	if !serviceCfg.CookieSecure {
		slog.Warn("COOKIE_SECURE=false: the session cookie is sent over plain HTTP; use this only for local development")
	}
	clientIPs := auth.NewClientIPResolver(serviceCfg.TrustedProxyCIDRs)
	auth.SetAuditClientIP(clientIPs)
	tokenFailures := auth.NewWindow(auth.TokenFailureMax, auth.TokenFailureWindow, nil) // shared by the admin API and /mcp
	authMW := auth.Middleware(auth.MiddlewareConfig{
		Sessions:     sessionMgr,
		Tokens:       apiTokens,
		TokenLimiter: tokenFailures,
		ClientIP:     clientIPs,
		// Routes keyed by a job id check the job's app against a scoped token's apps.
		JobApp: func(jobID string) (string, bool) {
			job, err := q.GetJob(jobID)
			if err != nil {
				return "", false // unknown job or lookup failure: 404 (fail closed)
			}
			return job.AppID, true
		},
	})
	sessionHandler := admin.NewSessionHandler(admin.SessionHandlerConfig{
		Sessions: sessionMgr,
		Users:    adminUsers,
		Limiter:  auth.NewLoginLimiter(nil),
		ClientIP: clientIPs,
	})
	tokensHandler := admin.NewTokensHandler(apiTokens)
	tokensHandler.SetLegacyCreate(serviceCfg.LegacyTokenCreate)
	tokensHandler.SetAppLookup(func(id string) bool { _, err := appStore.Get(id); return err == nil })
	if serviceCfg.LegacyTokenCreate {
		slog.Warn("LEGACY_TOKEN_CREATE is on: POST /tokens without scopes still creates a full-access legacy token; set LEGACY_TOKEN_CREATE=false to require scoped tokens")
	}
	adminEventHub.SetTokenChecker(tokensHandler) // 4401 when a socket's API token is revoked (T089 CR-4)
	accountHandler := admin.NewAccountHandler(adminUsers, sessionMgr, filepath.Join(filepath.Dir(serviceCfg.QueueDBPath), store.InitialAdminPasswordFile))
	releasesHandler := admin.NewReleasesHandler(appStore, githubClient, gitlabClient)
	releasesHandler.SetDeployQueue(q) // a new job of an app expires its cached releases (T047)
	appEnvStore, err := store.NewAppEnvStore(db)
	if err != nil {
		slog.Error("app env store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	appEnvHandler := admin.NewAppEnvHandler(appStore, appEnvStore)
	envFlags, err := store.NewEnvFlagsStore(db)
	if err != nil {
		slog.Error("env flags store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	appEnvHandler.SetEnvFlags(envFlags)
	// 003 FR-016: logs, job logs, errorMsg and deploy notifications are redacted.
	secretSource := admin.NewEnvSecretSource(appStore, appEnvStore, envFlags)
	adminAPIHandler.SetSecretSource(secretSource)
	idempotency := store.NewIdempotencyStore(db) // 003 FR-029a: Idempotency-Key of /webhook and the manual deploy
	adminAPIHandler.SetIdempotencyStore(idempotency)
	go sweepIdempotency(ctx, idempotency)
	jobsHandler := admin.NewJobsHandler(appStore, q, jobWaiter) // 003 FR-024, FR-026
	jobsHandler.SetSecretSource(secretSource)
	coord.SetRedactor(secretSource.Redactor)
	appArgsStore, err := store.NewAppArgsStore(db)
	if err != nil {
		slog.Error("app args store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	appArgsHandler := admin.NewAppArgsHandler(appStore, appArgsStore)
	rollbackOps := ops.NewRollback(ops.RollbackConfig{Apps: appStore, Queue: q, Cache: releaseCache})
	adminAPIHandler.SetRollback(rollbackOps) // 003 FR-044
	configVersions, err := store.NewConfigVersionStore(db)
	if err != nil {
		slog.Error("config version store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	configEnvOps := ops.NewEnv(appStore, appEnvStore)
	configEnvOps.SetFlags(envFlags)
	configApply = ops.NewConfigApply(ops.ConfigApplyConfig{
		Apps: appStore, Env: configEnvOps, EnvStore: appEnvStore, Flags: envFlags, Args: appArgsStore, Versions: configVersions, Queue: q,
	})
	adminAPIHandler.SetConfigApply(configApply) // 003 FR-049
	preflightOps := newPreflight(appStore, q, appEnvStore, appArgsStore, githubClient, gitlabClient, dlClient)
	adminAPIHandler.SetPreflight(preflightOps) // 003 FR-047
	// 003 G (FR-040, FR-060): the diagnosis of a failed deploy and the notes agents leave the owner.
	feedbackStore := store.NewFeedbackStore(db)
	go sweepFeedback(ctx, feedbackStore)
	adminAPIHandler.SetFeedback(feedbackStore)
	diagnoseOps := ops.NewDiagnose(ops.DiagnoseConfig{
		Apps: appStore, Jobs: q,
		Preflight: preflightOps.Run,
		Log: func(app store.App, jobID string, lines int) (string, error) {
			text, err := q.GetJobLog(jobID)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(text) == "" { // the job kept no log: the service's own journal
				text, _ = deploy.CaptureServiceLogsBounded(app.ServiceName, lines, store.MaxJobLogBytes)
			}
			return secretSource.Redactor(app.ID).Redact(text), nil // FR-016
		},
	})
	adminAPIHandler.SetDiagnose(diagnoseOps)
	mcpServiceOps := ops.NewService(appStore, appEnvStore, appArgsStore)
	exposed := listenExposed(serviceCfg.ListenAddr, serviceCfg.TrustedProxyCIDRs)
	if exposed {
		slog.Warn("listening on a non-loopback address while TRUSTED_PROXY_CIDRS is set: a client that reaches this port directly can forge the proxy headers; bind to 127.0.0.1 behind the proxy", "addr", serviceCfg.ListenAddr)
	}
	var proposalsSvc *ops.Proposals // built below, once the handlers whose changes it runs exist
	contextOps := ops.NewContext(appStore, q, appEnvStore, envFlags, appArgsStore, ops.ContextConfig{
		Version: llmstxt.Version, ListenExposure: exposed, Releases: contextReleases(githubClient, gitlabClient),
		CacheBytes: releaseCache.Bytes,
		Proposals:  func(g ops.Grant) []any { return pendingProposals(proposalsSvc, g) },
	})
	contextHandler := admin.NewContextHandler(contextOps) // 003 FR-038
	contextHandler.SetTrustsProxy(clientIPs.TrustsRemote)
	serviceUnitHandler := admin.NewServiceUnitAdminHandler(appStore, appEnvStore, appArgsStore)
	systemLogsHandler := admin.NewSystemLogsHandler(serviceCfg.SelfServiceName)
	proposalStore, err := store.NewProposalStore(db)
	if err != nil {
		slog.Error("proposal store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	manifestPlanStore, err := store.NewManifestPlanStore(db)
	if err != nil {
		slog.Error("manifest plan store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	manifestsSvc := ops.NewManifests(ops.ManifestsConfig{Apps: appStore, Env: configEnvOps, Args: appArgsStore, Plans: manifestPlanStore})
	// 003 P (FR-058): the outgoing webhooks hear of deploys, proposals and crash loops.
	outgoingStore, err := store.NewOutgoingWebhookStore(db)
	if err != nil {
		slog.Error("outgoing webhook store init failed", "err", err)
		db.Close()
		os.Exit(1)
	}
	outgoingDispatcher := newOutgoingDispatcher(outgoingStore)
	outgoingHandler := admin.NewOutgoingWebhooksHandler(outgoingStore)
	coord.SetEventEmitter(outgoingDispatcher.Emit)
	proposalsSvc = ops.NewProposals(ops.ProposalsConfig{
		Store: proposalStore,
		Apps:  appStore,
		// FR-035: the owner hears of a proposal on Telegram (no approve button; the text is redacted per app).
		Notifier: ops.MultiAnnouncer(ops.NewProposalNotifier(func() ops.Notifier { return coord }, func(appID, text string) string {
			if appID == "" {
				return redact.Text(text)
			}
			return secretSource.Redactor(appID).Redact(text)
		}), ops.NewProposalEventAnnouncer(outgoingDispatcher.Emit)),
		Actions: append(admin.NewProposalActions(admin.ProposalActionDeps{
			API: adminAPIHandler, Env: appEnvHandler, Unit: serviceUnitHandler,
			GitHub: githubConfigHandler, Telegram: telegramHandler,
			// 003 M: the server has no configured public URL, so the webhook URL of a registered
			// app is relative ("/webhook"); the agent knows the origin it reached the server on.
			Register: ops.NewRegister(ops.RegisterConfig{Apps: appStore, Service: mcpServiceOps}),
		}), admin.NewManifestSensitiveAction(adminAPIHandler, manifestsSvc), admin.NewOutgoingWebhookAction(outgoingHandler)),
	})
	manifestsSvc.SetProposals(proposalsSvc)
	manifestsHandler := admin.NewManifestsHandler(manifestsSvc, adminAPIHandler)
	manifestsHandler.StartSweeper(ctx, 10*time.Minute)
	proposalsHandler := admin.NewProposalsHandler(proposalsSvc, accountHandler.Reauth()) // 003 F: the password check of a highest approval shares the account limiter
	proposalsHandler.StartSweeper(ctx, time.Minute)
	startCrashloopWatch(ctx, appStore, q, ops.NewCrashloopNotifier(func() ops.Notifier { return coord }, func(appID, text string) string {
		return secretSource.Redactor(appID).Redact(text) // the notice names the app and unit only; the redactor is the same backstop
	}).WithEvents(outgoingDispatcher.Emit))
	serviceUnitHandler.SetSecretSource(secretSource)
	systemLogsHandler.SetSecretSource(secretSource)
	// Protocol-3 mutation events (specs/002 plan.md section 4): every handler publishes
	// after its change is committed.
	adminAPIHandler.SetEventPublisher(adminEventHub)
	appEnvHandler.SetEventPublisher(adminEventHub)
	appArgsHandler.SetEventPublisher(adminEventHub)
	serviceUnitHandler.SetEventPublisher(adminEventHub)
	githubConfigHandler.SetEventPublisher(adminEventHub)
	gitlabConfigHandler.SetEventPublisher(adminEventHub)
	telegramHandler.SetEventPublisher(adminEventHub)
	tokensHandler.SetEventPublisher(adminEventHub)
	accountHandler.SetEventPublisher(adminEventHub)
	proposalsHandler.SetEventPublisher(adminEventHub)
	manifestsHandler.SetEventPublisher(adminEventHub)
	proposalsHandler.SetTrustsProxy(clientIPs.TrustsRemote)
	h := server.New(
		server.WithHostPorts(serviceCfg.ListenAddr),
		server.WithReadTimeout(45*time.Second),
		server.WithWriteTimeout(45*time.Second),
		server.WithIdleTimeout(90*time.Second),
		server.WithKeepAliveTimeout(time.Minute),
		server.WithMaxRequestBodySize(16*1024*1024),
		server.WithMaxHeaderBytes(1<<20),
		server.WithMaxKeepBodySize(4*1024*1024),
		server.WithReadBufferSize(4*1024),
		server.WithKeepAlive(true),
		server.WithExitWaitTime(30*time.Second),
		server.WithNetwork("tcp"),
	)
	admin.SetupMiddlewareWithOptions(h, admin.SecurityHeadersConfig{HSTS: serviceCfg.CookieSecure})
	// publicPage lets the static admin shell load without a session (Q-17: it holds no
	// data; every data endpoint and the event socket sit behind authMW).
	publicPage := func(ctx context.Context, c *app.RequestContext) { c.Next(ctx) }
	// The release notes are embedded; a file that does not parse is a build error that
	// `make changelog-check` and the tests catch, so refusing to start is the last guard.
	changelogEntries, err := changelog.Embedded()
	if err != nil {
		slog.Error("embedded docs/changelog.md is invalid; refusing to start", "err", err)
		os.Exit(1)
	}
	RegisterAll(h, Deps{
		Changelog:   admin.NewChangelogHandler(changelogEntries, llmstxt.Version),
		AuthMW:      authMW,
		PublicPage:  publicPage,
		ClientIPs:   clientIPs,
		Admission:   admissionSvc,
		DeployJobs:  webhook.JobsConfig{Apps: appStore, Jobs: q, Waiter: jobWaiter},
		Idempotency: idempotency,
		Session:     sessionHandler,
		Tokens:      tokensHandler,
		EventHub:    adminEventHub,
		Account:     accountHandler,
		Telegram:    telegramHandler,
		GitHub:      githubConfigHandler,
		GitLab:      gitlabConfigHandler,
		AppEnv:      appEnvHandler,
		AppArgs:     appArgsHandler,
		AdminAPI:    adminAPIHandler,
		Releases:    releasesHandler,
		ServiceUnit: serviceUnitHandler,
		SystemLogs:  systemLogsHandler,
		Audit:       admin.NewAuditHandler(auditStore),
		Jobs:        jobsHandler,
		Context:     contextHandler,
		Proposals:   proposalsHandler,
		Manifests:   manifestsHandler,
		Outgoing:    outgoingHandler,
		MCP: mcp.NewServer(mcp.Config{
			Auth:           auth.NewTokenAuthenticator(apiTokens, adminUsers, nil),
			ClientIPs:      clientIPs,
			FailureLimiter: tokenFailures,
			ServerVersion:  llmstxt.Version,
			// 003 G (T090): the tools run over the same service layer as the REST handlers.
			Tools: mcp.NewToolRegistry(mcp.NewHandlers(&mcp.Services{
				Apps: appStore, Queue: q, Waiter: jobWaiter, Context: contextOps,
				Preflight: preflightOps, Diagnose: diagnoseOps, Rollback: rollbackOps, ConfigApply: configApply,
				Env: configEnvOps, Args: appArgsStore, Proposals: proposalsSvc, Manifests: manifestsSvc, Feedback: feedbackStore,
				Audit: auditStore, Idempotency: idempotency,
				ServiceDetails: deploy.InspectService,
				ServiceControl: func(appID, action string, before, after func()) (*ops.ControlResult, error) {
					return mcpServiceOps.Control(appID, action, before, func() {
						if after != nil {
							after()
						}
						adminEventHub.RefreshService(appID) // the service topic follows at once
					})
				},
				ServiceLog: mcpServiceOps.Logs,
				Redact:     func(appID, text string) string { return secretSource.Redactor(appID).Redact(text) },
				Publish: func(evs ...events.Event) {
					for _, e := range evs {
						adminEventHub.PublishEvent(e)
					}
				},
			})),
		}),
	})
	go func() {
		slog.Info("starting", "addr", serviceCfg.ListenAddr)
		if err := h.Run(); err != nil {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}()
	<-ctx.Done()
	slog.Info("shutting down")
	coord.Wait()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := h.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown error", "err", err)
	}
	adminEventHub.Close() // stop and reap the journalctl of the live log stream
}

// sessionRetention is how long expired or revoked session rows are kept.
const sessionRetention = 7 * 24 * time.Hour

// cleanSessions deletes stale session rows at start and then every hour.
func cleanSessions(ctx context.Context, sessions *store.AdminSessionStore) {
	run := func() {
		n, err := sessions.DeleteStale(time.Now().Add(-sessionRetention))
		if err != nil {
			slog.Warn("session cleanup failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted stale admin sessions", "count", n)
		}
	}
	run()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// sweepAudit deletes audit rows older than the retention at start and then every hour
// (003 FR-020, Q15: 90 days by default).
func sweepAudit(ctx context.Context, audit *store.AuditStore, retentionDays int) {
	run := func() {
		n, err := sweepAuditOnce(audit, time.Now(), retentionDays)
		if err != nil {
			slog.Warn("audit retention sweep failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted old audit rows", "count", n, "retention_days", retentionDays)
		}
	}
	run()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

func sweepAuditOnce(audit *store.AuditStore, now time.Time, retentionDays int) (int64, error) {
	return audit.Sweep(now.AddDate(0, 0, -retentionDays))
}

// queueSelfDeployResolver settles a self-deploy job in the queue.
type queueSelfDeployResolver struct{ q *store.DeployQueue }

func (r queueSelfDeployResolver) MarkSelfDeploySucceeded(jobID string) error {
	return r.q.MarkDone(jobID, true, "", nil)
}

// MarkSelfDeployRolledBack settles a self-deploy the guard rolled back (the new binary did
// not start) with ONE terminal update carrying rolled_back, the failure code and the phase
// (003 NC-15, NC-19): observers never see it finished without its rollback flag.
func (r queueSelfDeployResolver) MarkSelfDeployRolledBack(jobID, message string) error {
	_, err := r.q.MarkTerminal(store.TerminalUpdate{
		ID: jobID, Status: "failed", ErrorMsg: message,
		FailureCode: deploy.FailRestartFailed, PhaseAtEnd: "restarting", RolledBack: true,
	})
	return err
}

// sweepIdempotency removes Idempotency-Key answers older than 24 h, hourly (003 FR-029a, Q15).
// sweepFeedback deletes the notes agents left once they are older than the retention (90 days).
func sweepFeedback(ctx context.Context, st *store.FeedbackStore) {
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		if n, err := st.Sweep(time.Now().Add(-store.FeedbackRetention)); err != nil {
			slog.Warn("feedback sweep failed", "err", err)
		} else if n > 0 {
			slog.Info("old feedback deleted", "deleted", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sweepIdempotency(ctx context.Context, st *store.IdempotencyStore) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if n, err := st.Sweep(time.Now().Add(-store.IdempotencyTTL)); err != nil {
			slog.Warn("idempotency sweep failed", "err", err)
		} else if n > 0 {
			slog.Info("idempotency keys expired", "deleted", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
