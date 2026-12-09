package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/cancel"
	"github.com/izzamoe/auto-deploy/internal/download"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"github.com/izzamoe/auto-deploy/internal/store"
)

var (
	systemctlTimeout = 30 * time.Second
	runSystemctl     = func(name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
		defer cancel()
		cmdArgs := append([]string{name}, args...)
		cmd := exec.CommandContext(ctx, "systemctl", cmdArgs...)
		return cmd.CombinedOutput()
	}
	// runSystemctlQuery runs a read-only systemctl query and returns ONLY its standard output
	// (T089 CR-5): the service watcher maps the lines of `is-active -- u1 … uN` to apps by
	// position, so a warning on stderr must never be read as a line of the answer.
	runSystemctlQuery = func(name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
		defer cancel()
		cmdArgs := append([]string{name}, args...)
		return exec.CommandContext(ctx, "systemctl", cmdArgs...).Output()
	}
	renameFile             = os.Rename
	chmodFile              = os.Chmod
	deployHealthCheckSleep = time.Sleep
	// runJournalctl keeps at most maxJournalReadBytes (the TAIL) of journalctl's output, so
	// "lines=all" on a huge journal cannot exhaust memory (FR-050, FR-058).
	runJournalctl = func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "journalctl", args...)
		buf := &tailBuffer{max: maxJournalReadBytes}
		cmd.Stdout, cmd.Stderr = buf, buf
		err := cmd.Run()
		return buf.Bytes(), err
	}
)

// cancelPollFallback is the safety-net interval of the cancel watcher (FR-048).
var cancelPollFallback = 2 * time.Second

// maxJournalReadBytes bounds what one journalctl invocation may keep in memory.
const maxJournalReadBytes = 4 << 20

// tailBuffer is an io.Writer that keeps only the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > 2*b.max {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) Bytes() []byte {
	if len(b.buf) > b.max {
		return b.buf[len(b.buf)-b.max:]
	}
	return b.buf
}

// defaultJournalctlLines is how many recent journal lines CaptureServiceLogs
// fetches when capturing a deploy's logs.
const defaultJournalctlLines = 200

// CaptureServiceLogs returns the recent systemd journal for serviceName (the
// last defaultJournalctlLines lines), used to diagnose why a deploy's health
// check failed. It never returns an error: on a non-zero journalctl exit the
// combined output (which usually explains the problem) is returned as-is, so
// the caller always has something to show or store.
func CaptureServiceLogs(serviceName string) string {
	return CaptureServiceLogsLines(serviceName, defaultJournalctlLines)
}

// CaptureServiceLogsLines is CaptureServiceLogs with a caller-chosen line
// count: lines > 0 fetches the last lines entries, lines <= 0 fetches the full
// available journal (no -n limit). Used by the live log viewers so operators
// can widen the window. It never returns an error, matching CaptureServiceLogs.
func CaptureServiceLogsLines(serviceName string, lines int) string {
	if strings.TrimSpace(serviceName) == "" {
		return ""
	}
	args := []string{"-u", serviceName, "--no-pager"}
	if lines > 0 {
		args = append(args, "-n", strconv.Itoa(lines))
	} else {
		args = append(args, "--no-tail")
	}
	out, err := runJournalctl(args...)
	if err != nil {
		if len(out) > 0 {
			return string(out)
		}
		return fmt.Sprintf("failed to read logs for %s: %v", serviceName, err)
	}
	return string(out)
}

// CaptureServiceLogsBounded is CaptureServiceLogsLines limited to maxBytes of the newest
// output; truncated reports that older output was cut (the log then starts with a
// one-line marker). FR-058: live log responses are bounded in bytes AND lines.
func CaptureServiceLogsBounded(serviceName string, lines, maxBytes int) (log string, truncated bool) {
	return store.CapLogTail(CaptureServiceLogsLines(serviceName, lines), maxBytes)
}

// journalCursorPrefix starts the line `journalctl --show-cursor` prints after the entries.
const journalCursorPrefix = "-- cursor: "

// CaptureServiceLogsWithCursor is CaptureServiceLogsBounded plus the journal cursor of the
// last entry (`--show-cursor`, specs/002 FR-009): the output keeps journalctl's default text
// format; the trailing "-- cursor: …" line is taken out of the log and returned as cursor
// ("" when journalctl printed none). The stream of logs:system continues after it.
func CaptureServiceLogsWithCursor(serviceName string, lines, maxBytes int) (log string, truncated bool, cursor string) {
	if strings.TrimSpace(serviceName) == "" {
		return "", false, ""
	}
	args := []string{"-u", serviceName, "--no-pager"}
	if lines > 0 {
		args = append(args, "-n", strconv.Itoa(lines))
	} else {
		args = append(args, "--no-tail")
	}
	args = append(args, "--show-cursor")
	out, err := runJournalctl(args...)
	text := string(out)
	if err != nil && len(out) == 0 {
		text = fmt.Sprintf("failed to read logs for %s: %v", serviceName, err)
	}
	trimmed := strings.TrimRight(text, "\n")
	if i := strings.LastIndex(trimmed, "\n"); strings.HasPrefix(trimmed[i+1:], journalCursorPrefix) {
		cursor = strings.TrimSpace(strings.TrimPrefix(trimmed[i+1:], journalCursorPrefix))
		if i < 0 {
			text = ""
		} else {
			text = trimmed[:i+1]
		}
	}
	log, truncated = store.CapLogTail(text, maxBytes)
	return log, truncated, cursor
}

// CaptureServiceLogsSince returns serviceName's systemd journal limited to
// entries emitted at or after since. Unlike CaptureServiceLogs (which returns
// an arbitrary tail of recent output), this scopes the result to a single
// deploy's execution window — the logs printed between when the deploy started
// and when it finished (its restart plus health-check window) — so a job's
// stored log shows exactly what the freshly-restarted service emitted before it
// became healthy or died, rather than unrelated output from a long-running
// process. The since bound is passed to journalctl as "@<unix-seconds>", which
// systemd interprets as an absolute UTC timestamp (no timezone ambiguity). It
// never returns an error, matching CaptureServiceLogs.
func CaptureServiceLogsSince(serviceName string, since time.Time) string {
	if strings.TrimSpace(serviceName) == "" {
		return ""
	}
	args := []string{"-u", serviceName, "--no-pager", "--since", fmt.Sprintf("@%d", since.Unix())}
	out, err := runJournalctl(args...)
	if err != nil {
		if len(out) > 0 {
			return string(out)
		}
		return fmt.Sprintf("failed to read logs for %s: %v", serviceName, err)
	}
	return string(out)
}

// SetRunJournalctlForTest overrides the journalctl-invoking function and
// returns a restore func, so other packages' tests can stub log capture
// without invoking the real journalctl binary.
func SetRunJournalctlForTest(fn func(args ...string) ([]byte, error)) (restore func()) {
	original := runJournalctl
	runJournalctl = fn
	return func() { runJournalctl = original }
}

const maxArtifactBytes int64 = 100 * 1024 * 1024

var errDeployCanceled = errors.New("deploy canceled at safe checkpoint")

// ArtifactResolver resolves where and how to download an app's release
// artifact from its provider ("github" or "gitlab"; "" = github). It is
// implemented by *vcs.Resolver, which routes to the GitHub client (with a token:
// an authenticated API asset URL plus auth headers, which works for private
// repositories; without: the public browser download URL) or to the GitLab client
// (the asset link resolved through the GitLab Releases API, with PRIVATE-TOKEN).
// A nil resolver falls back to the public GitHub URL for GitHub apps, keeping the
// unauthenticated public-repo path working with no extra dependencies.
type ArtifactResolver interface {
	ArtifactDownload(ctx context.Context, provider, repo, tag, artifact string) (url string, headers map[string]string, err error)
}

// resolveArtifactDownload asks resolver for the artifact URL and headers. With no
// resolver a GitHub app falls back to the public download URL; any other provider
// is an error — a GitLab app must never silently download from github.com.
func resolveArtifactDownload(ctx context.Context, resolver ArtifactResolver, provider, repo, tag, artifact string) (string, map[string]string, error) {
	if resolver == nil {
		if p := store.NormalizeProvider(provider); p != store.ProviderGitHub {
			return "", nil, fmt.Errorf("no artifact resolver configured for provider %q", p)
		}
		return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, tag, artifact), nil, nil
	}
	return resolver.ArtifactDownload(ctx, store.NormalizeProvider(provider), repo, tag, artifact)
}

func downloadBinaryContext(ctx context.Context, url, tmpPath string, tracker *progress.ProgressTracker, appID string, client *http.Client, headers map[string]string, maxBytes int64) (store.DownloadSummary, error) {
	slog.Info("downloading", "url", url)
	resp, err := download.DownloadWithRetryContext(ctx, client, url, headers, nil)
	if err != nil {
		return store.DownloadSummary{}, WithFailureCode(classifyFetch(err), fmt.Errorf("download failed: %w", err))
	}
	defer resp.Body.Close()
	if maxBytes < 0 {
		return store.DownloadSummary{}, WithFailureCode(FailInternalError, fmt.Errorf("download too large: invalid max bytes %d", maxBytes))
	}
	if resp.ContentLength > maxBytes {
		return store.DownloadSummary{}, WithFailureCode(FailArtifactTooLarge, fmt.Errorf("download too large: content length %d exceeds max %d", resp.ContentLength, maxBytes))
	}

	f, err := os.Create(tmpPath)
	if err != nil {
		return store.DownloadSummary{}, WithFailureCode(FailInstallFailed, fmt.Errorf("create tmp file: %w", err))
	}

	reader := progress.NewCountingReader(resp.Body, resp.ContentLength, func(downloaded, total int64, speedBPS float64) {
		tracker.Update(appID, downloaded, total, speedBPS)
	})

	downloadStart := time.Now()
	probeLimit := max(maxBytes+1, maxBytes)
	// 003 FR-029: a failed copy is a download failure when reading the network failed and
	// an install failure when writing the host file failed (the v1 text is the same).
	sink := &recordingWriter{w: f}
	written, err := io.Copy(sink, io.LimitReader(reader, probeLimit))
	if err != nil {
		cleanupRejectedDownload(f, tmpPath)
		if ctx.Err() != nil {
			return store.DownloadSummary{}, ctx.Err()
		}
		code := FailDownloadFailed
		if sink.err != nil {
			code = FailInstallFailed
		}
		if resp.ContentLength >= 0 && written != resp.ContentLength {
			return store.DownloadSummary{}, WithFailureCode(code, fmt.Errorf("download incomplete: wrote %d bytes, expected %d: %w", written, resp.ContentLength, err))
		}
		return store.DownloadSummary{}, WithFailureCode(code, fmt.Errorf("write tmp file: %w", err))
	}
	if ctx.Err() != nil {
		cleanupRejectedDownload(f, tmpPath)
		return store.DownloadSummary{}, ctx.Err()
	}
	if written > maxBytes {
		cleanupRejectedDownload(f, tmpPath)
		return store.DownloadSummary{}, WithFailureCode(FailArtifactTooLarge, fmt.Errorf("download too large: wrote %d bytes, max %d", written, maxBytes))
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		cleanupRejectedDownload(f, tmpPath)
		return store.DownloadSummary{}, WithFailureCode(FailDownloadFailed, fmt.Errorf("download incomplete: wrote %d bytes, expected %d", written, resp.ContentLength))
	}
	if err := f.Close(); err != nil {
		os.Remove(tmpPath)
		return store.DownloadSummary{}, WithFailureCode(FailInstallFailed, fmt.Errorf("write tmp file: %w", err))
	}

	duration := time.Since(downloadStart)
	var avgSpeed float64
	if duration > 0 {
		avgSpeed = float64(written) / duration.Seconds()
	}

	return store.DownloadSummary{
		Bytes:      written,
		DurationMs: duration.Milliseconds(),
		SpeedBPS:   avgSpeed,
	}, nil
}

func cleanupRejectedDownload(f *os.File, tmpPath string) {
	f.Close()
	os.Remove(tmpPath)
}

// recordingWriter remembers whether writing the host file failed (vs reading the body).
type recordingWriter struct {
	w   io.Writer
	err error
}

func (r *recordingWriter) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil {
		r.err = err
	}
	return n, err
}

func validateDownloadedArtifact(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return WithFailureCode(FailInstallFailed, fmt.Errorf("artifact validation: stat artifact: %w", err))
	}
	if info.Size() == 0 {
		return WithFailureCode(FailArtifactEmpty, fmt.Errorf("artifact validation: empty artifact"))
	}
	if info.Size() < 4 {
		return WithFailureCode(FailArtifactEmpty, fmt.Errorf("artifact validation: too small: %d bytes", info.Size()))
	}

	ef, err := os.Open(path)
	if err != nil {
		return WithFailureCode(FailInstallFailed, fmt.Errorf("artifact validation: open artifact: %w", err))
	}
	defer ef.Close()

	magic := make([]byte, 4)
	if _, err := io.ReadFull(ef, magic); err != nil {
		return WithFailureCode(FailInstallFailed, fmt.Errorf("artifact validation: read magic bytes: %w", err))
	}
	if magic[0] != 0x7f || magic[1] != 'E' || magic[2] != 'L' || magic[3] != 'F' {
		return WithFailureCode(FailArtifactInvalidELF, fmt.Errorf("artifact validation: invalid binary: not an ELF executable"))
	}

	return nil
}

// DeployArtifact deploys app's release from the app's provider. The
// ArtifactResolver resolves the download URL and authentication (required for
// assets in private repositories); a nil resolver downloads a GitHub app from the
// public GitHub URL without authentication and refuses any other provider.
func DeployArtifact(app *store.App, jobID, tag string, tracker *progress.ProgressTracker, client *http.Client, control *cancel.CancelService, resolver ArtifactResolver) (store.DownloadSummary, error) {
	return DeployArtifactContext(context.Background(), app, jobID, tag, tracker, client, control, resolver)
}

// DeployArtifactContext is DeployArtifact with a parent context: when it is canceled
// (process shutdown, FR-044) the download stops, and a self-deploy that is waiting for
// its own restart is released.
func DeployArtifactContext(parent context.Context, app *store.App, jobID, tag string, tracker *progress.ProgressTracker, client *http.Client, control *cancel.CancelService, resolver ArtifactResolver) (store.DownloadSummary, error) {
	tracker.Start(app.ID, jobID, tag)
	// B10: whatever path returns (cancel checkpoints included), the tracker entry
	// ends terminal. A deploy canceled mid-way is "failed" for the tracker (its
	// phases have no "canceled"); the job status itself is "canceled".
	defer tracker.FailIfActive(app.ID, jobID)

	// FR-040 defense in depth: an app row written before validation existed (or by a
	// path that skipped it) must not reach the filesystem or systemctl with an unsafe
	// binary path, service name, repo or artifact name.
	if errs := ValidateAppInput(AppInput{Provider: app.Provider, BinaryPath: app.BinaryPath, ServiceName: app.ServiceName, GithubRepo: app.GithubRepo, ArtifactName: app.ArtifactName, RunAsUser: app.RunAsUser, HealthURL: app.HealthURL}); len(errs) > 0 {
		return store.DownloadSummary{}, WithFailureCode(FailAppInvalid, fmt.Errorf("edit app: %s is invalid (%s); this stored value predates input validation and must be corrected before the app can be deployed", errs[0].Field, errs[0].Message))
	}

	tmpPath := app.BinaryPath + ".tmp"

	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()

	// Ensure the target directory exists before writing the temp file. On a
	// first-ever deploy the binary's parent directory may not exist yet, which
	// otherwise fails as "create tmp file: ... no such file or directory".
	if dir := filepath.Dir(app.BinaryPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			tracker.Fail(app.ID)
			return store.DownloadSummary{}, WithFailureCode(FailInstallFailed, fmt.Errorf("create binary directory %s: %w", dir, err))
		}
	}

	downloadCtx, stopDownloadCancelWatcher := deployDownloadContext(parent, jobID, control)
	var summary store.DownloadSummary
	var err error
	// 003 H: a rollback to a release the cache still holds needs no download (SC-009).
	cachePath, _ := cachedRelease(parent, app.ID, tag)
	fromCache := false
	if cachePath != "" {
		if summary, err = copyCachedRelease(cachePath, tmpPath); err == nil {
			fromCache = true
		} else {
			slog.Warn("rollback: the cached release could not be copied; downloading it again", "app", app.ID, "tag", tag, "err", err)
			err = nil
		}
	}
	// FR-067: a webhook deploy waits (bounded) for an asset that is still being uploaded.
	for waited := time.Duration(0); !fromCache; waited += artifactWaitInterval {
		var url string
		var headers map[string]string
		url, headers, err = resolveArtifactDownload(downloadCtx, resolver, app.Provider, app.GithubRepo, tag, app.ArtifactName)
		if err != nil {
			err = WithFailureCode(classifyFetch(err), fmt.Errorf("resolve artifact download: %w", err))
		} else {
			summary, err = downloadBinaryContext(downloadCtx, url, tmpPath, tracker, app.ID, client, headers, maxArtifactBytes)
		}
		if err == nil || !waitsForAsset(downloadCtx, resolver, app.Provider, app.GithubRepo, tag, app.ArtifactName, err, waited) {
			break
		}
		slog.Info("release asset not uploaded yet; waiting", "job_id", jobID, "app", app.ID, "tag", tag, "waited", waited)
		if werr := artifactWaitSleep(downloadCtx, artifactWaitInterval); werr != nil {
			err = werr // canceled or shutting down while waiting
			break
		}
		if control != nil {
			if requested, cerr := control.IsCancelRequested(jobID); cerr == nil && requested {
				err = context.Canceled
				break
			}
		}
	}
	stopDownloadCancelWatcher()
	if err != nil {
		if parent.Err() != nil && errors.Is(err, parent.Err()) {
			// 003 NC-18: the server is stopping; this is not a cancel of the job.
			tracker.Fail(app.ID)
			return store.DownloadSummary{}, WithFailureCode(FailInterrupted, fmt.Errorf("deploy interrupted: the server stopped during the download: %w", err))
		}
		if errors.Is(err, context.Canceled) && control != nil {
			if cancelErr := finishCanceledCleanup(control, jobID, tmpPath); cancelErr != nil {
				tracker.Fail(app.ID)
				return store.DownloadSummary{}, cancelErr
			}
			return store.DownloadSummary{}, errDeployCanceled
		}
		tracker.Fail(app.ID)
		return store.DownloadSummary{}, err
	}
	if cancelErr := checkpointCleanupTemp(control, jobID, cancel.DeployPhaseDownloaded, tmpPath); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}
	tracker.SetPhase(app.ID, progress.ProgressStageValidating)
	if cancelErr := checkpointCleanupTemp(control, jobID, cancel.DeployPhaseValidating, tmpPath); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}

	if err := validateDownloadedArtifact(tmpPath); err != nil {
		tracker.Fail(app.ID)
		return summary, err
	}
	// FR-045: ELF type + architecture, then the release digest (Q-14).
	var sum string
	var verified bool
	var verifyErr error
	if rs, isRollback := rollbackSourceOf(parent); isRollback {
		sum, verified, verifyErr = verifyRolledBack(downloadCtx, app, resolver, tag, tmpPath, rs.ExpectedSHA256)
	} else {
		sum, verified, verifyErr = verifyArtifact(downloadCtx, app, resolver, tag, tmpPath)
	}
	summary.SHA256, summary.Verified = sum, verified
	if verifyErr != nil {
		tracker.Fail(app.ID)
		return summary, verifyErr
	}

	if err := chmodFile(tmpPath, 0755); err != nil {
		tracker.Fail(app.ID)
		return summary, WithFailureCode(FailInstallFailed, fmt.Errorf("chmod: %w", err))
	}

	backupPath := app.BinaryPath + ".bak"
	backupCreated := false
	tracker.SetPhase(app.ID, progress.ProgressStageBackingUp)
	if cancelErr := checkpointCleanupTemp(control, jobID, cancel.DeployPhaseBackingUp, tmpPath); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}

	// FR-043/FR-044: the transaction marker is written before anything is touched and
	// removed once the binary is consistent again (deploy succeeded, rollback restored
	// the old binary, or nothing was changed). A crash in between leaves it for the
	// startup recovery.
	_, statErr := os.Stat(app.BinaryPath)
	hadBinary := statErr == nil
	markerPath := deployingMarkerPath(app.BinaryPath)
	if err := writeDeployingMarker(app.BinaryPath, jobID, tag, hadBinary); err != nil {
		tracker.Fail(app.ID)
		return summary, WithFailureCode(FailInstallFailed, fmt.Errorf("write deploy marker: %w", err))
	}
	leaveMarker := false
	defer func() {
		if !leaveMarker {
			_ = os.Remove(markerPath)
		}
	}()

	if hadBinary {
		slog.Info("backup", "from", app.BinaryPath, "to", backupPath)
		if err := makeBackup(app.BinaryPath, backupPath); err != nil {
			tracker.Fail(app.ID)
			return summary, WithFailureCode(FailInstallFailed, fmt.Errorf("backup: %w", err))
		}
		backupCreated = true
	}
	if cancelErr := checkpointRestoreBackup(control, jobID, tmpPath, backupPath, app.BinaryPath, backupCreated); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}

	slog.Info("replacing binary")
	tracker.SetPhase(app.ID, progress.ProgressStageInstalling)
	cleanup = false
	leaveMarker = true // from here on only a restored binary or a success closes the transaction
	if err := installBinary(tmpPath, app.BinaryPath); err != nil {
		// rename is atomic: the old binary is still in place. Drop the backup of this
		// attempt and the temp file; nothing was changed.
		cleanup = true
		leaveMarker = false
		tracker.Fail(app.ID)
		if backupCreated {
			_ = os.Remove(backupPath)
		}
		return summary, WithFailureCode(FailInstallFailed, fmt.Errorf("replace binary: %w", err))
	}
	if cancelErr := checkpointRollbackInstalled(control, jobID, cancel.DeployPhaseInstalling, app, backupPath, backupCreated); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}

	slog.Info("restarting service", "service", app.ServiceName)
	tracker.SetPhase(app.ID, progress.ProgressStageRestarting)
	if IsSelfApp(app) {
		// Q-19: this process is the one that dies on restart.
		if err := selfDeployRestart(parent, app, jobID, backupPath); err != nil {
			if errors.Is(err, store.ErrSelfDeployInFlight) {
				return summary, err // the new process settles the job; marker + pending stay
			}
			var guardErr *selfGuardError
			if errors.As(err, &guardErr) {
				// Nothing was restarted: just put the previous binary back. The new binary
				// was installed, so that restore is a rollback (003 NC-19): rolled_back = 1
				// via store.ErrRolledBack; the service could not be restarted safely
				// (restart_failed); a failed restore is rollback_failed.
				tracker.Fail(app.ID)
				if !backupCreated {
					return summary, WithFailureCode(FailRollbackUnavail, err)
				}
				if restoreErr := restoreBackup(backupPath, app.BinaryPath); restoreErr != nil {
					return summary, WithFailureCode(FailRollbackFailed, fmt.Errorf("%w; restoring the previous binary failed: %v", err, restoreErr))
				}
				return summary, WithFailureCode(FailRestartFailed, fmt.Errorf("%w; the previous binary was restored: %w", err, store.ErrRolledBack))
			}
			return summary, rollbackInstalled(app, tracker, backupPath, backupCreated, WithFailureCode(FailRestartFailed, err))
		}
	} else if out, err := systemctlUnit("restart", app.ServiceName); err != nil {
		// B9: the new binary is installed but the service will not start. Put
		// the previous binary back and restart it instead of leaving it down.
		// 003 FR-029: a unit systemd does not know is unit_missing, not a restart failure.
		code := FailRestartFailed
		if unitNotFound(app.ServiceName) {
			code = FailUnitMissing
		}
		cause := WithFailureCode(code, fmt.Errorf("restart service: %w: %s", err, strings.TrimSpace(string(out))))
		return summary, rollbackInstalled(app, tracker, backupPath, backupCreated, cause)
	}
	if cancelErr := checkpointRollbackInstalled(control, jobID, cancel.DeployPhaseRestarting, app, backupPath, backupCreated); cancelErr != nil {
		if errors.Is(cancelErr, errDeployCanceled) {
			return summary, cancelErr
		}
		tracker.Fail(app.ID)
		return summary, cancelErr
	}

	tracker.SetPhase(app.ID, progress.ProgressStageHealthcheck)
	baseline, haveBaseline := readNRestarts(app.ServiceName)
	if !haveBaseline {
		// 003 NC-26: never skip the crash-loop check silently. The warning goes to the
		// progress and the server log, not to deploy_log (the app's untrusted journal).
		slog.Warn("health check: crashloop_check_skipped: systemd does not report NRestarts, the crash-loop check is skipped",
			"job_id", jobID, "app", app.ID, "service", app.ServiceName)
		tracker.Warn(app.ID, warnCrashloopCheckSkipped)
	}
	unhealthy, abort := runHealthGate(healthGate{
		serviceName: app.ServiceName, healthURL: app.HealthURL, baseline: baseline, haveBaseline: haveBaseline,
		startup: healthStartupOf(app.StartupTimeoutSec),
		soak:    time.Duration(max(app.SoakSec, 0)) * time.Second,
		checkpoint: func() error {
			return checkpointRollbackInstalled(control, jobID, cancel.DeployPhaseHealthcheck, app, backupPath, backupCreated)
		},
		soakCheckpoint: func() error {
			return checkpointRollbackInstalled(control, jobID, cancel.DeployPhaseSoak, app, backupPath, backupCreated)
		},
		enterSoak: func() { tracker.SetPhase(app.ID, progress.ProgressStageSoak) },
	})
	if abort != nil {
		if errors.Is(abort, errDeployCanceled) {
			return summary, abort
		}
		tracker.Fail(app.ID)
		return summary, abort
	}
	if unhealthy == nil {
		leaveMarker = false
		tracker.Finish(app.ID)
		return summary, nil
	}

	slog.Error("rolling back", "reason", unhealthy.Error())
	return summary, rollbackInstalled(app, tracker, backupPath, backupCreated, fmt.Errorf("service failed the health check after deploy: %w", unhealthy))
}

// rollbackInstalled restores the previous binary (backupPath -> app.BinaryPath)
// after the freshly installed one failed to run, and restarts the service. It
// always finishes the tracker as failed and returns an error that starts with
// cause and ends with the outcome of the rollback:
//   - no backup: "rollback unavailable: no previous binary backup";
//   - the restore or the restart of the old binary failed: the failure is
//     reported verbatim and the error does NOT wrap store.ErrRolledBack;
//   - success: "rolled back ..." and the error wraps store.ErrRolledBack so the
//     coordinator sets deploy_jobs.rolled_back = 1.
//
// The failed new binary is replaced by the rename, so no .bak is left behind.
func rollbackInstalled(app *store.App, tracker *progress.ProgressTracker, backupPath string, backupCreated bool, cause error) error {
	tracker.SetPhase(app.ID, progress.ProgressStageRollback)
	defer tracker.Fail(app.ID)
	// 003 FR-029: the rollback outcome decides the code when the rollback itself failed;
	// a missing unit stays unit_missing (restarting the old binary fails for the same
	// reason, it is not a separate rollback failure).
	unitMissing := FailureCodeOf(cause) == FailUnitMissing
	if !backupCreated {
		err := fmt.Errorf("%w; rollback unavailable: no previous binary backup", cause)
		if unitMissing {
			return err
		}
		return WithFailureCode(FailRollbackUnavail, err)
	}
	if err := restoreBackup(backupPath, app.BinaryPath); err != nil {
		return WithFailureCode(FailRollbackFailed, fmt.Errorf("%w; rollback rename failed: %v", cause, err))
	}
	if out, err := systemctlUnit("restart", app.ServiceName); err != nil {
		err := fmt.Errorf("%w; rollback restart failed: %v: %s", cause, err, strings.TrimSpace(string(out)))
		if unitMissing {
			return err
		}
		return WithFailureCode(FailRollbackFailed, err)
	}
	// 003 FR-046: the restored binary is checked too. Only evidence that it is dead (the unit
	// failed or stopped, or it restarts itself in a loop) makes the rollback unhealthy.
	if dead := rollbackBinaryDead(app.ServiceName); dead != nil {
		return WithFailureCode(FailRollbackUnhealthy, fmt.Errorf("%w; the rolled-back binary is also unhealthy: %v; %w", cause, dead, store.ErrRolledBack))
	}
	return fmt.Errorf("%w; rolled back to the previous binary and restarted it: %w", cause, store.ErrRolledBack)
}

// warnCrashloopCheckSkipped is the progress warning of a health check that could not
// watch the restart counter (003 NC-26).
const warnCrashloopCheckSkipped = "crashloop_check_skipped"

// unitNotFound reports whether systemd does not know the unit (LoadState=not-found). It is
// asked only after a restart failed; an unreadable answer is not "missing".
func unitNotFound(serviceName string) bool {
	out, err := systemctlUnit("show", serviceName, "-p", "LoadState", "--value")
	return err == nil && strings.TrimSpace(string(out)) == "not-found"
}

func deployDownloadContext(parent context.Context, jobID string, control *cancel.CancelService) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	if control == nil {
		return ctx, cancel
	}
	done := make(chan struct{})
	notify, unsubscribe := control.Subscribe()
	go func() {
		defer close(done)
		defer unsubscribe()
		// FR-048: a cancel request in this process is delivered by notification; the
		// ticker is only the fallback for a request that was missed.
		ticker := time.NewTicker(cancelPollFallback)
		defer ticker.Stop()
		for {
			// Check first: a request may have landed before the subscription existed.
			requested, err := control.IsCancelRequested(jobID)
			if err == nil && requested {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-notify:
			case <-ticker.C:
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func finishCanceledCleanup(control *cancel.CancelService, jobID, tmpPath string) error {
	if _, err := control.Checkpoint(jobID, cancel.DeployPhaseDownloading); err != nil {
		return err
	}
	if err := removeIfExists(tmpPath); err != nil {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseCleanupFailed); checkpointErr != nil {
			return checkpointErr
		}
		return fmt.Errorf("cancel cleanup temp: %w", err)
	}
	if _, err := control.Checkpoint(jobID, cancel.DeployPhaseCleanupComplete); err != nil {
		return err
	}
	return nil
}

func checkpointCleanupTemp(control *cancel.CancelService, jobID string, phase cancel.DeployPhase, tmpPath string) error {
	if control == nil {
		return nil
	}
	decision, err := control.Checkpoint(jobID, phase)
	if err != nil || !decision.CancelRequested {
		return err
	}
	if err := removeIfExists(tmpPath); err != nil {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseCleanupFailed); checkpointErr != nil {
			return checkpointErr
		}
		return fmt.Errorf("cancel cleanup temp: %w", err)
	}
	if _, err := control.Checkpoint(jobID, cancel.DeployPhaseCleanupComplete); err != nil {
		return err
	}
	return errDeployCanceled
}

func checkpointRestoreBackup(control *cancel.CancelService, jobID, tmpPath, backupPath, binaryPath string, backupCreated bool) error {
	if control == nil {
		return nil
	}
	decision, err := control.Checkpoint(jobID, cancel.DeployPhaseBackupComplete)
	if err != nil || !decision.CancelRequested {
		return err
	}
	if err := removeIfExists(tmpPath); err != nil {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseCleanupFailed); checkpointErr != nil {
			return checkpointErr
		}
		return fmt.Errorf("cancel cleanup temp: %w", err)
	}
	if backupCreated {
		if err := restoreBackup(backupPath, binaryPath); err != nil {
			if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseRollbackFailed); checkpointErr != nil {
				return checkpointErr
			}
			return fmt.Errorf("cancel restore backup: %w", err)
		}
	}
	if _, err := control.Checkpoint(jobID, cancel.DeployPhaseRollbackComplete); err != nil {
		return err
	}
	return errDeployCanceled
}

func checkpointRollbackInstalled(control *cancel.CancelService, jobID string, phase cancel.DeployPhase, app *store.App, backupPath string, backupCreated bool) error {
	if control == nil {
		return nil
	}
	decision, err := control.Checkpoint(jobID, phase)
	if err != nil || !decision.CancelRequested {
		return err
	}
	if !backupCreated {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseSystemInconsistent); checkpointErr != nil {
			return checkpointErr
		}
		return fmt.Errorf("cancel rollback unavailable: no previous binary backup")
	}
	if err := restoreBackup(backupPath, app.BinaryPath); err != nil {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseRollbackFailed); checkpointErr != nil {
			return checkpointErr
		}
		return fmt.Errorf("cancel rollback rename failed: %w", err)
	}
	if out, err := systemctlUnit("restart", app.ServiceName); err != nil {
		if _, checkpointErr := control.Checkpoint(jobID, cancel.DeployPhaseRollbackFailed); checkpointErr != nil {
			return checkpointErr
		}
		return WithFailureCode(FailRollbackFailed, fmt.Errorf("cancel rollback restart failed: %w: %s", err, string(out)))
	}
	// 003 NC-19: the installed binary was replaced by the previous one: a rollback, written
	// before the checkpoint ends the job (waiters read the complete row).
	control.MarkRolledBack(jobID)
	if _, err := control.Checkpoint(jobID, cancel.DeployPhaseRollbackComplete); err != nil {
		return err
	}
	return errDeployCanceled
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
