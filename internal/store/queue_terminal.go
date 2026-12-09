package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 003 A (FR-026, FR-027, research R-A3): a job ends with ONE statement that writes every
// terminal column, and only then are the observers told (a waiter never reads a half-ended
// row: rolled_back = 0 before MarkRolledBack, NC-15). Several observers may subscribe
// (AddJobObserver); SetJobObserver keeps its single "primary" slot for the admin hub.

// JobCanceled is a job the cancel service ended (pending -> canceled at once, or
// cancel_requested -> canceled/failed at a checkpoint; NC-17). The admin hub publishes these
// itself (cancel.EventSink) and ignores this kind; waiters use it.
const JobCanceled = "canceled"

// TerminalUpdate is everything MarkTerminal writes when a job ends.
type TerminalUpdate struct {
	ID               string
	Status           string // succeeded | failed | canceled
	ErrorMsg         string
	FailureCode      string
	PhaseAtEnd       string
	RolledBack       bool
	ArtifactSHA256   string
	ArtifactVerified bool
	Summary          *DownloadSummary
}

// MarkTerminal ends a job that is in_progress or cancel_requested with one UPDATE of every
// terminal column (status, error_msg, failure_code, phase_at_end, finished_at, rolled_back,
// artifact_sha256/verified, download stats) and then notifies the observers (JobFinished).
// changed=false: the job had already ended (the cancel service did it) and nothing is told.
func (q *DeployQueue) MarkTerminal(u TerminalUpdate) (changed bool, err error) {
	if c := q.cols(); !c.v1 || !c.v3 {
		// A database without the v1/v3 columns (only tests of v1.18.0 code): the v1 end.
		if err := q.MarkDone(u.ID, u.Status == "succeeded", u.ErrorMsg, u.Summary); err != nil {
			return false, err
		}
		return true, nil
	}
	var nullMsg *string
	if u.ErrorMsg != "" {
		nullMsg = &u.ErrorMsg
	}
	var bytes, durationMs int64
	var speed float64
	if u.Summary != nil {
		bytes, durationMs, speed = u.Summary.Bytes, u.Summary.DurationMs, u.Summary.SpeedBPS
	}
	res, err := q.db.Exec(
		`UPDATE deploy_jobs SET status = ?, error_msg = ?, failure_code = ?, phase_at_end = ?, rolled_back = ?,
		        artifact_sha256 = CASE WHEN ? <> '' THEN ? ELSE artifact_sha256 END,
		        artifact_verified = CASE WHEN ? <> '' THEN ? ELSE artifact_verified END,
		        download_bytes = ?, download_duration_ms = ?, download_speed_bps = ?,
		        finished_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		  WHERE id = ? AND status IN ('in_progress', 'cancel_requested')`,
		u.Status, nullMsg, u.FailureCode, u.PhaseAtEnd, boolInt(u.RolledBack),
		u.ArtifactSHA256, u.ArtifactSHA256, u.ArtifactSHA256, boolInt(u.ArtifactVerified),
		bytes, durationMs, speed, u.ID,
	)
	q.InvalidateActiveJobsCache()
	if err != nil {
		return false, fmt.Errorf("deploy_queue: mark terminal: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if q.observing() {
		t := JobTransition{Kind: JobFinished, JobID: u.ID, Status: u.Status}
		if job, gerr := q.GetJob(u.ID); gerr == nil && job != nil {
			t.AppID, t.Tag, t.Trigger = job.AppID, job.Tag, job.Trigger
		}
		q.notify(t)
	}
	return true, nil
}

// jobColumns reports which job columns exist (finished_at: migration v1; started_at: migration v3, 003 phase 1): a queue opened without store.Migrate
// (tests of v1.18.0 code) has neither. Positive answers are cached (columns never vanish);
// a negative one is checked again next time. Call it OUTSIDE a transaction: the database
// has a single connection.
type jobColumns struct{ v1, v3 bool }

func (q *DeployQueue) cols() jobColumns {
	if c := q.colsCache.Load(); c != nil {
		return *c
	}
	var c jobColumns
	rows, err := q.db.Query(`SELECT name FROM pragma_table_info('deploy_jobs')`)
	if err != nil {
		return c
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			switch name {
			case "finished_at":
				c.v1 = true
			case "started_at":
				c.v3 = true
			}
		}
	}
	if c.v1 && c.v3 {
		q.colsCache.Store(&c)
	}
	return c
}

func (c jobColumns) startedAt() string {
	if c.v3 {
		return ", started_at = CURRENT_TIMESTAMP"
	}
	return ""
}

func (c jobColumns) finishedAt() string {
	if c.v1 {
		return ", finished_at = CURRENT_TIMESTAMP"
	}
	return ""
}

// FinishedAtSQL is ", finished_at = CURRENT_TIMESTAMP" when the column exists (for the
// cancel service's own UPDATEs), else "". Call it outside a transaction.
func (q *DeployQueue) FinishedAtSQL() string { return q.cols().finishedAt() }

// NotifyJobCanceled tells the observers that the cancel service ended job id (after its own
// committed UPDATE, NC-17).
func (q *DeployQueue) NotifyJobCanceled(id string) {
	if !q.observing() {
		return
	}
	t := JobTransition{Kind: JobCanceled, JobID: id}
	if job, err := q.GetJob(id); err == nil && job != nil {
		t.AppID, t.Tag, t.Trigger, t.Status = job.AppID, job.Tag, job.Trigger, job.Status
	}
	q.notify(t)
}

// SetJobOutcome writes the failure code, the end phase ("" keeps it) and, when rolledBack,
// the rolled-back flag of a job another component (the cancel service) ends; call it
// before telling the observers. A database without the 003 columns ignores it. Call it
// outside a transaction.
func (q *DeployQueue) SetJobOutcome(id, failureCode, phaseAtEnd string, rolledBack bool) error {
	if c := q.cols(); !c.v1 || !c.v3 {
		return nil
	}
	_, err := q.db.Exec(
		`UPDATE deploy_jobs SET failure_code = ?, phase_at_end = CASE WHEN ? <> '' THEN ? ELSE phase_at_end END,
		        rolled_back = CASE WHEN ? = 1 THEN 1 ELSE rolled_back END WHERE id = ?`,
		failureCode, phaseAtEnd, phaseAtEnd, boolInt(rolledBack), id)
	if err != nil {
		return fmt.Errorf("deploy_queue: set job outcome: %w", err)
	}
	return nil
}

// CanceledPendingSQL is the SET addition of a pending job the cancel service ends
// (failure code canceled, phase queued) when the 003 columns exist, else "". Call it
// outside a transaction.
func (q *DeployQueue) CanceledPendingSQL() string {
	if c := q.cols(); c.v1 && c.v3 {
		return ", failure_code = 'canceled', phase_at_end = 'queued'"
	}
	return ""
}

// CancelPendingOfDisabledApp ends every pending job of a disabled app (003 NC-20, FR-062):
// status canceled, failure code app_disabled, phase queued; each ended job is reported to
// the observers. A database without the 003 columns gets the v1 columns only. Call it
// outside a transaction.
func (q *DeployQueue) CancelPendingOfDisabledApp(appID string) ([]string, error) {
	extra := q.cols().finishedAt()
	if c := q.cols(); c.v1 && c.v3 {
		extra += ", failure_code = 'app_disabled', phase_at_end = 'queued'"
	}
	rows, err := q.db.Query(
		`UPDATE deploy_jobs SET status = 'canceled', error_msg = 'canceled: the app is disabled', updated_at = CURRENT_TIMESTAMP`+extra+`
		  WHERE app_id = ? AND status = 'pending' RETURNING id, tag, trigger_type`, appID)
	if err != nil {
		return nil, fmt.Errorf("deploy_queue: cancel pending of a disabled app: %w", err)
	}
	var ended []JobTransition
	for rows.Next() {
		t := JobTransition{Kind: JobFinished, AppID: appID, Status: "canceled", PreviousStatus: "pending"}
		if err := rows.Scan(&t.JobID, &t.Tag, &t.Trigger); err != nil {
			rows.Close()
			return nil, err
		}
		ended = append(ended, t)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(ended) == 0 {
		return nil, nil
	}
	q.InvalidateActiveJobsCache()
	ids := make([]string, 0, len(ended))
	for _, t := range ended {
		ids = append(ids, t.JobID)
		if q.observing() {
			q.notify(t)
		}
	}
	return ids, nil
}

// JobDetail is a job row with the 003 columns (FR-024, FR-027).
type JobDetail struct {
	JobRecord
	FailureCode      string
	PhaseAtEnd       string
	RolledBack       bool
	ArtifactSHA256   string
	ArtifactVerified bool
	RequestedBy      string
	StartedAt        *time.Time
	FinishedAt       *time.Time
}

// ErrJobNotFound is returned by GetJobDetail for an unknown id.
var ErrJobNotFound = errors.New("job not found")

// IsTerminalStatus reports whether a job status is final.
func IsTerminalStatus(s string) bool {
	return s == "succeeded" || s == "failed" || s == "canceled"
}

// GetJobDetail returns one job with its terminal columns.
func (q *DeployQueue) GetJobDetail(id string) (*JobDetail, error) {
	var d JobDetail
	var rolled, verified int
	var started, finished sql.NullString
	err := q.db.QueryRow(
		`SELECT id, app_id, tag, status, trigger_type, COALESCE(retry_of_job_id, ''), COALESCE(error_msg, ''), download_bytes, download_duration_ms, download_speed_bps, created_at, updated_at,
		        failure_code, phase_at_end, rolled_back, artifact_sha256, artifact_verified, requested_by, CAST(started_at AS TEXT), CAST(finished_at AS TEXT)
		   FROM deploy_jobs WHERE id = ?`, id,
	).Scan(&d.ID, &d.AppID, &d.Tag, &d.Status, &d.Trigger, &d.RetryOfJobID, &d.ErrorMsg, &d.DownloadBytes, &d.DownloadDurationMs, &d.DownloadSpeedBPS, &d.CreatedAt, &d.UpdatedAt,
		&d.FailureCode, &d.PhaseAtEnd, &rolled, &d.ArtifactSHA256, &verified, &d.RequestedBy, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrJobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("deploy_queue: job detail: %w", err)
	}
	d.RolledBack, d.ArtifactVerified = rolled != 0, verified != 0
	for _, p := range []struct {
		src sql.NullString
		dst **time.Time
	}{{started, &d.StartedAt}, {finished, &d.FinishedAt}} {
		if p.src.Valid && p.src.String != "" {
			if v, perr := parseDBTime(p.src.String); perr == nil {
				*p.dst = &v
			}
		}
	}
	return &d, nil
}
