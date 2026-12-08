package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/izzamoe/auto-deploy/internal/auth"
	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/ops"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
	"github.com/izzamoe/auto-deploy/internal/telegram"
)

// sleepOrDone waits for d or until ctx is cancelled. It reports false when ctx
// was cancelled, so callers can return promptly during shutdown.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// pollFallback is how often an idle coordinator re-checks the queue when no
// notification arrived (FR-048): a safety net, not the primary mechanism.
var pollFallback = 2 * time.Second

// Job-history retention (Q-16, FR-050): the newest 200 finished jobs per app are kept;
// the cleanup runs at start and every 6 hours.
var (
	retainJobsPerApp  = 200
	retentionInterval = 6 * time.Hour
)

type CoordinatorRunner func(app *store.App, jobID, tag string) (store.DownloadSummary, error)

type Coordinator struct {
	apps     *store.AppStore
	listApps func() ([]store.App, error)                                                        // seam: tests count the idle queries (B23)
	markDone func(id string, success bool, errMsg string, summary *store.DownloadSummary) error // seam: tests inject failures (B26)
	// terminal holds, per job being ended, what markDone writes besides the status: rolled
	// back, artifact digest (003: one terminal UPDATE, NC-15).
	terminalMu sync.Mutex
	terminal   map[string]store.TerminalUpdate
	q          *store.DeployQueue
	runner     CoordinatorRunner
	tracker    *progress.ProgressTracker
	notifier   telegram.Notifier
	// redactorFor gives the redactor of an app for the deploy notification (003 FR-016).
	redactorFor func(appID string) *redact.Redactor
	logCapturer func(serviceName string, since time.Time) string
	// releaseCache keeps the binary of a succeeded deploy for an offline rollback (003 FR-045).
	releaseCache ReleaseCache
	// publicURL is the origin the deploy notification links to ("" = the path alone; FR-058).
	publicURL string
	// emit receives deploy.finished for the outgoing webhooks (FR-058).
	emit   func(event string, data map[string]any)
	events cancel.EventSink
	wg     sync.WaitGroup
	wake   chan struct{} // buffered(1): "look at the queue now" (FR-048)

	mu         sync.Mutex
	activeApps map[string]bool
	// ctx is the context of Start: once it ends the server is stopping, and a job that
	// fails because of it is interrupted, not failed by itself (003 NC-18).
	ctx context.Context
}

func NewCoordinator(apps *store.AppStore, q *store.DeployQueue, runner CoordinatorRunner, tracker *progress.ProgressTracker) *Coordinator {
	c := &Coordinator{
		apps:       apps,
		listApps:   apps.List,
		q:          q,
		runner:     runner,
		tracker:    tracker,
		notifier:   telegram.NopNotifier{},
		activeApps: make(map[string]bool),
		wake:       make(chan struct{}, 1),
	}
	c.markDone = c.markJobTerminal // MarkTerminal with the run's extras (003 R-A3)
	return c
}

// Wake asks the scheduler to look at the queue now; it never blocks and coalesces.
func (c *Coordinator) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// SetEventSink attaches the sink that receives a job_status event after every job
// the coordinator itself moves to a terminal status (events-ws.md 3.4). Safe to
// call before Start; nil disables the announcements.
func (c *Coordinator) SetEventSink(s cancel.EventSink) {
	c.mu.Lock()
	c.events = s
	c.mu.Unlock()
}

// SetRedactor sets how the deploy notification of an app is redacted (its secret env
// values; the credential patterns apply anyway).
func (c *Coordinator) SetRedactor(fn func(appID string) *redact.Redactor) {
	c.mu.Lock()
	c.redactorFor = fn
	c.mu.Unlock()
}

func (c *Coordinator) redact(appID, text string) string {
	c.mu.Lock()
	fn := c.redactorFor
	c.mu.Unlock()
	if fn == nil {
		return redact.Text(text)
	}
	return fn(appID).Redact(text)
}

// ReleaseCache is what the coordinator needs of the release cache: keep the binary installed at
// binaryPath as the release tag of the app; its sha256 is the one the deploy verified.
type ReleaseCache interface {
	Add(appID, tag, binaryPath, sha256 string) error
}

// SetReleaseCache makes a succeeded deploy fill the release cache. A cache that fails (a full
// disk) is a warning only: the deploy has succeeded. Safe to call before Start; nil disables it.
func (c *Coordinator) SetReleaseCache(rc ReleaseCache) {
	c.mu.Lock()
	c.releaseCache = rc
	c.mu.Unlock()
}

func (c *Coordinator) cacheRelease(app store.App, tag, sha string) {
	c.mu.Lock()
	rc := c.releaseCache
	c.mu.Unlock()
	if rc == nil || sha == "" {
		return
	}
	if err := rc.Add(app.ID, tag, app.BinaryPath, sha); err != nil {
		slog.Warn("coordinator: release not cached; a rollback to it will download again", "app", app.ID, "tag", tag, "err", err)
	}
}

// SetNotifier attaches a Telegram (or other) notifier used to announce
// deploy outcomes. It defaults to telegram.NopNotifier{} so callers of
// NewCoordinator never need a nil check. Safe to call before Start.
func (c *Coordinator) SetNotifier(n telegram.Notifier) {
	if n == nil {
		n = telegram.NopNotifier{}
	}
	c.mu.Lock()
	c.notifier = n
	c.mu.Unlock()
}

// SetLogCapturer attaches a function that returns a service's journal since a
// given time (e.g. deploy.CaptureServiceLogsSince). When set, the coordinator
// snapshots the service log after every completed deploy — scoped to that
// deploy's execution window — and stores it on the job, so a failed deploy's
// health-check logs can be reviewed later. Safe to call before Start; a nil
// capturer disables the feature.
func (c *Coordinator) SetLogCapturer(fn func(serviceName string, since time.Time) string) {
	c.mu.Lock()
	c.logCapturer = fn
	c.mu.Unlock()
}

func (c *Coordinator) Start(ctx context.Context) {
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
	// FR-048: a new job wakes the scheduler; the fallback ticker only covers lost wakes
	// and out-of-process changes (an app enabled, a restored database).
	c.q.SetEnqueueHook(c.Wake)
	c.wg.Go(func() {
		c.schedule(ctx)
	})

	c.wg.Go(func() {
		run := func() {
			if n, err := c.q.PruneHistory(retainJobsPerApp); err != nil {
				slog.Warn("coordinator: history retention failed", "err", err)
			} else if n > 0 {
				slog.Info("coordinator: pruned old deploy jobs", "deleted", n, "keep_per_app", retainJobsPerApp)
			}
		}
		run()
		ticker := time.NewTicker(retentionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	})

	if c.tracker != nil {
		c.wg.Go(func() {
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					c.tracker.Cleanup()
				}
			}
		})
	}
}

// stopping reports whether the server is shutting down.
func (c *Coordinator) stopping() bool {
	c.mu.Lock()
	ctx := c.ctx
	c.mu.Unlock()
	return ctx != nil && ctx.Err() != nil
}

// outcome classifies a finished run (003 FR-029, contracts/failure-codes.md rules 1-3):
// the failure code from the error type (a failure caused by the shutdown is interrupted)
// and the phase the job ended in, taken before the tracker showed "failed".
func (c *Coordinator) outcome(appID, jobID string, err error) (code, phase string) {
	code = deploy.FailureCodeOf(err)
	if err != nil && c.stopping() && (errors.Is(err, context.Canceled) || code == deploy.FailInternalError) {
		code = deploy.FailInterrupted
	}
	rollback := false
	if c.tracker != nil {
		phase, rollback = c.tracker.PhaseAtEnd(appID, jobID)
	}
	switch {
	case err == nil:
		phase = progress.ProgressStageSucceeded
	case strings.HasPrefix(code, "rollback_"):
		phase = progress.ProgressStageRollback
	case phase == "" && rollback:
		phase = progress.ProgressStageRollback
	}
	return code, phase
}

func (c *Coordinator) Wait() {
	c.wg.Wait()
}

func (c *Coordinator) schedule(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		apps, err := c.listApps()
		if err != nil {
			slog.Error("coordinator: list apps failed", "err", err)
			if !sleepOrDone(ctx, time.Second) {
				return
			}
			continue
		}

		dispatched := false
		for i := range apps {
			app := apps[i]
			if !app.Enabled {
				// 003 NC-20: its pending jobs would otherwise stay pending forever.
				if ids, err := c.q.CancelPendingOfDisabledApp(app.ID); err != nil {
					slog.Error("coordinator: end pending jobs of a disabled app failed", "app", app.ID, "err", err)
				} else if len(ids) > 0 {
					slog.Info("coordinator: pending jobs of a disabled app canceled", "app", app.ID, "jobs", len(ids))
				}
				continue
			}

			c.mu.Lock()
			busy := c.activeApps[app.ID]
			c.mu.Unlock()
			if busy {
				continue
			}

			id, tag, err := c.q.DequeueNext(app.ID)
			if err != nil {
				slog.Error("coordinator: dequeue failed", "app", app.ID, "err", err)
				continue
			}
			if id == "" {
				continue
			}

			c.mu.Lock()
			c.activeApps[app.ID] = true
			c.mu.Unlock()

			dispatched = true
			c.wg.Add(1)
			go c.runDeploy(app, id, tag)
		}

		if !dispatched {
			if !c.waitForWork(ctx) {
				return
			}
		}
	}
}

// waitForWork blocks until a wake notification, the fallback interval or shutdown;
// it reports false on shutdown.
func (c *Coordinator) waitForWork(ctx context.Context) bool {
	timer := time.NewTimer(pollFallback)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-c.wake:
		return true
	case <-timer.C:
		return true
	}
}

func (c *Coordinator) runDeploy(app store.App, jobID, tag string) {
	defer c.wg.Done()
	defer func() {
		c.mu.Lock()
		delete(c.activeApps, app.ID)
		c.mu.Unlock()
		c.Wake() // jobs queued behind this one can start now
	}()

	// Timestamp before the deploy runs so the job's stored log can be scoped to
	// exactly this deploy's window (download, restart, health check) rather than
	// an arbitrary tail of the service's journal.
	deployStart := time.Now()
	summary, err := c.safeRun(&app, jobID, tag)
	if errors.Is(err, store.ErrSelfDeployInFlight) {
		// FR-144: auto-deploy is replacing itself; the restarted process settles this job.
		slog.Info("coordinator: self-deploy in flight; the next process settles the job", "app", app.ID, "job", jobID)
		return
	}
	// The status just BEFORE MarkDone tells whether MarkDone ends the job: a job the
	// cancel service already ended (canceled/failed at a checkpoint) was announced
	// by it, MarkDone is then a no-op and nothing is announced twice.
	var statusBefore string
	if job, jobErr := c.q.GetJob(jobID); jobErr == nil && job != nil {
		statusBefore = job.Status
	}
	success := err == nil

	var errMsg string
	if err != nil {
		errMsg = err.Error()
	}

	var summaryPtr *store.DownloadSummary
	if summary.Bytes > 0 {
		summaryPtr = &summary
	}

	rolledBack := errors.Is(err, store.ErrRolledBack)
	failureCode, phaseAtEnd := c.outcome(app.ID, jobID, err)
	// 003 (NC-15): status, failure code, end phase, rolled back and the artifact digest are
	// written by ONE UPDATE, so whoever is told that the job ended reads the complete row.
	c.setTerminalExtra(jobID, store.TerminalUpdate{RolledBack: rolledBack, ArtifactSHA256: summary.SHA256, ArtifactVerified: summary.Verified,
		FailureCode: failureCode, PhaseAtEnd: phaseAtEnd})
	if markErr := c.markDoneWithRetry(jobID, success, errMsg, summaryPtr); markErr != nil {
		slog.Error("coordinator: mark done failed", "id", jobID, "err", markErr)
	}
	c.setTerminalExtra(jobID, store.TerminalUpdate{}) // done with it
	if rolledBack {
		// rolled_back is already in the terminal row; MarkRolledBack (idempotent) keeps the
		// v1 "rolled_back" transition after "finished" for the existing observers.
		if rbErr := c.q.MarkRolledBack(jobID); rbErr != nil {
			slog.Error("coordinator: mark rolled back failed", "id", jobID, "err", rbErr)
		}
		auth.AuditBackground(auth.EventDeployRollback, "appId", app.ID, "jobId", jobID, "tag", tag)
	}
	if statusBefore == "in_progress" || statusBefore == "cancel_requested" {
		c.publishJobStatus(app, jobID, tag, statusBefore, success, rolledBack)
	}

	c.captureJobLog(app.ServiceName, jobID, deployStart)

	if success {
		c.cacheRelease(app, tag, summary.SHA256)
		slog.Info("coordinator: deploy succeeded", "app", app.ID, "tag", tag)
	} else {
		slog.Error("coordinator: deploy failed", "app", app.ID, "tag", tag, "err", err)
	}
	c.notifyOutcome(app, jobID, tag, success, failureCode, rolledBack, errMsg)
}

// SetPublicURL sets the origin the deploy notification links to (the job in the dashboard). Only a
// plain http(s) origin is used; with none the link is the path alone. Safe to call before Start.
func (c *Coordinator) SetPublicURL(u string) {
	c.mu.Lock()
	c.publicURL = u
	c.mu.Unlock()
}

// notifyOutcome tells the owner how the deploy ended (003 P, FR-058): the job id, the failure code
// and a link to the job. The error and then the whole text go through the redactor of the app, so
// no secret value leaves in the message, the link included.
func (c *Coordinator) notifyOutcome(app store.App, jobID, tag string, success bool, failureCode string, rolledBack bool, errMsg string) {
	c.mu.Lock()
	base := c.publicURL
	c.mu.Unlock()
	text := ops.DeployOutcomeMessage(base, ops.DeployNotice{AppName: app.Name, Tag: tag, JobID: jobID, Succeeded: success,
		FailureCode: failureCode, RolledBack: rolledBack, Error: c.redact(app.ID, errMsg)})
	c.notify(c.redact(app.ID, text))

	c.mu.Lock()
	emit := c.emit
	c.mu.Unlock()
	if emit != nil {
		status := "succeeded"
		if !success {
			status = "failed"
		}
		emit("deploy.finished", map[string]any{"appId": app.ID, "app": app.Name, "tag": tag, "jobId": jobID, "status": status,
			"failureCode": failureCode, "rolledBack": rolledBack, "error": c.redact(app.ID, errMsg)})
	}
}

// SetEventEmitter hands the outcome of every deploy to the outgoing webhooks (FR-058) as the event
// deploy.finished. The emitter must not block (the dispatcher delivers in the background). Safe to
// call before Start; nil turns it off.
func (c *Coordinator) SetEventEmitter(emit func(event string, data map[string]any)) {
	c.mu.Lock()
	c.emit = emit
	c.mu.Unlock()
}

// errRunnerPanic is the (generic) error stored for a job whose runner panicked. The
// panic value and stack go to the log only: they may contain secrets.
var errRunnerPanic = errors.New("internal error: the deploy crashed unexpectedly")

// safeRun calls the runner and turns a panic into a failed deploy (B26, FR-051), so one
// bad deploy cannot take the whole process, and with it every other app, down.
func (c *Coordinator) safeRun(app *store.App, jobID, tag string) (summary store.DownloadSummary, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("coordinator: the deploy runner panicked", "app", app.ID, "job", jobID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			summary, err = store.DownloadSummary{}, errRunnerPanic
		}
	}()
	return c.runner(app, jobID, tag)
}

// setTerminalExtra records (or, with a zero value, forgets) what ending job jobID writes
// besides its status.
func (c *Coordinator) setTerminalExtra(jobID string, u store.TerminalUpdate) {
	c.terminalMu.Lock()
	defer c.terminalMu.Unlock()
	if c.terminal == nil {
		c.terminal = map[string]store.TerminalUpdate{}
	}
	if u == (store.TerminalUpdate{}) {
		delete(c.terminal, jobID)
		return
	}
	c.terminal[jobID] = u
}

// markJobTerminal is the default markDone: one MarkTerminal with the run's extras.
func (c *Coordinator) markJobTerminal(id string, success bool, errMsg string, summary *store.DownloadSummary) error {
	c.terminalMu.Lock()
	u := c.terminal[id]
	c.terminalMu.Unlock()
	u.ID, u.ErrorMsg, u.Summary = id, errMsg, summary
	u.Status = "failed"
	if success {
		u.Status = "succeeded"
	}
	_, err := c.q.MarkTerminal(u)
	return err
}

// markDoneBackoff are the waits between MarkDone attempts (FR-051: a transient database
// error must not leave a finished job in_progress).
var markDoneBackoff = []time.Duration{200 * time.Millisecond, time.Second, 3 * time.Second}

func (c *Coordinator) markDoneWithRetry(jobID string, success bool, errMsg string, summary *store.DownloadSummary) error {
	err := c.markDone(jobID, success, errMsg, summary)
	for _, wait := range markDoneBackoff {
		if err == nil {
			return nil
		}
		slog.Warn("coordinator: mark done failed; retrying", "id", jobID, "err", err, "wait", wait)
		time.Sleep(wait)
		err = c.markDone(jobID, success, errMsg, summary)
	}
	return err
}

// publishJobStatus announces the terminal status of a job this coordinator just
// finished (events-ws.md 3.4). jobId is top-level AND in the payload (one release).
// errorCode is a stable machine code, never the raw error text.
func (c *Coordinator) publishJobStatus(app store.App, jobID, tag, previousStatus string, success, rolledBack bool) {
	c.mu.Lock()
	sink := c.events
	c.mu.Unlock()
	if sink == nil {
		return
	}
	status := cancel.JobStatusSucceeded
	payload := map[string]any{
		"jobId":          jobID,
		"previousStatus": previousStatus,
		"tag":            tag,
		"rolledBack":     rolledBack,
		"finishedAt":     time.Now().UTC().Format(time.RFC3339),
	}
	if !success {
		status = cancel.JobStatusFailed
		payload["errorCode"] = "deploy_failed"
		if rolledBack {
			payload["errorCode"] = "rolled_back"
		}
	}
	payload["status"] = status
	sink.BroadcastCancelEvent(cancel.CancelEvent{Type: cancel.CancelEventTypeJobStatus, AppID: app.ID, JobID: jobID, Payload: payload})
}

// captureJobLog snapshots the service's logs for this deploy's window — from
// since (when the deploy started) onward, via the configured capturer — and
// stores them on the job, so a completed (especially failed) deploy's logs can
// be reviewed later. Best-effort: failures are logged only.
func (c *Coordinator) captureJobLog(serviceName, jobID string, since time.Time) {
	c.mu.Lock()
	capture := c.logCapturer
	c.mu.Unlock()
	if capture == nil {
		return
	}
	logText := capture(serviceName, since)
	if logText == "" {
		return
	}
	if err := c.q.SaveJobLog(jobID, logText); err != nil {
		slog.Error("coordinator: save job log failed", "id", jobID, "err", err)
	}
}

// Notify sends a text through the notifier in use now (it follows the Telegram settings when
// they are saved). Other services (proposal announcements) share the deploy notifier this way.
func (c *Coordinator) Notify(text string) { c.notify(text) }

// notify announces a deploy outcome via the configured Notifier, if any.
func (c *Coordinator) notify(text string) {
	c.mu.Lock()
	n := c.notifier
	c.mu.Unlock()
	if n != nil {
		n.Notify(text)
	}
}
