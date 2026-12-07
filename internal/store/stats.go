package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Dashboard statistics (FR-026, NFR-001, Q-8). Everything is derived from ONE scan of
// the deploy_jobs rows of the last two windows, then bucketed in Go so that daily
// buckets follow any IANA zone (including DST and 30/45-minute offsets) instead of a
// fixed UTC offset in SQL.
//
// A job's "event time" is when it reached its outcome (updated_at, set by MarkDone and
// the cancel service) for finished jobs, and created_at for jobs that are still
// pending or running.

// ErrInvalidStatsRange is returned for a range other than 7 or 30 days.
var ErrInvalidStatsRange = errors.New("stats range must be 7 or 30 days")

// DailyBucket counts the finished jobs of one local calendar day.
type DailyBucket struct {
	Date      string // YYYY-MM-DD in the requested zone
	Succeeded int
	Failed    int
	Canceled  int
}

// StatsJob is a job of Stats.Recent.
type StatsJob struct {
	JobRecord
	RolledBack bool
}

// Stats is the payload of GET /admin/api/v1/stats.
type Stats struct {
	GeneratedAt time.Time
	RangeDays   int
	TZ          string
	Apps        struct{ Total, Enabled int }
	Deploys24h  struct {
		Total, Succeeded, Failed, Canceled int
		Hourly                             []int // 24 slots, oldest first: jobs per hour
	}
	Active      struct{ Running, Queued int }
	SuccessRate struct {
		Succeeded, Total int
		Rate             *float64 // nil when nothing finished in the window
		PreviousRate     *float64 // the same, for the preceding window of equal length
	}
	Daily     []DailyBucket
	Rollbacks int
	Recent    []StatsJob
}

const statsTimeLayout = "2006-01-02 15:04:05"

// Stats computes the dashboard data as of now for a range of 7 or 30 local days
// ending today in loc.
func (q *DeployQueue) Stats(now time.Time, rangeDays int, loc *time.Location) (*Stats, error) {
	return q.StatsForApps(now, rangeDays, loc, nil)
}

// StatsForApps is Stats computed from the jobs and apps of appIDs only (nil = every
// app): the dashboard of a scoped token, whose aggregates must not count other apps
// (003 FR-004).
func (q *DeployQueue) StatsForApps(now time.Time, rangeDays int, loc *time.Location, appIDs []string) (*Stats, error) {
	jobWhere, jobArgs := appIDFilter("app_id", appIDs)
	if rangeDays != 7 && rangeDays != 30 {
		return nil, ErrInvalidStatsRange
	}
	if loc == nil {
		loc = time.UTC
	}
	now = now.UTC()
	localNow := now.In(loc)
	// Local midnight of the first day of the current window and of the previous one.
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	winStart := todayStart.AddDate(0, 0, -(rangeDays - 1))
	prevStart := winStart.AddDate(0, 0, -rangeDays)
	dayStart24h := now.Add(-24 * time.Hour)

	scanFrom := prevStart
	if dayStart24h.Before(scanFrom) {
		scanFrom = dayStart24h
	}

	s := &Stats{GeneratedAt: now, RangeDays: rangeDays, TZ: loc.String()}
	s.Deploys24h.Hourly = make([]int, 24)

	// buckets for the window, in order
	s.Daily = make([]DailyBucket, rangeDays)
	index := make(map[string]int, rangeDays)
	for i := 0; i < rangeDays; i++ {
		date := winStart.AddDate(0, 0, i).Format("2006-01-02")
		s.Daily[i] = DailyBucket{Date: date}
		index[date] = i
	}

	rows, err := q.db.Query(
		`SELECT status, created_at, updated_at, rolled_back FROM deploy_jobs WHERE (created_at >= ? OR updated_at >= ?)`+jobWhere,
		append([]any{scanFrom.UTC().Format(statsTimeLayout), scanFrom.UTC().Format(statsTimeLayout)}, jobArgs...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("stats: scan jobs: %w", err)
	}
	var curOK, curFail, prevOK, prevFail int
	for rows.Next() {
		var status string
		var created, updated sql.NullTime
		var rolledBack int
		if err := rows.Scan(&status, &created, &updated, &rolledBack); err != nil {
			rows.Close()
			return nil, fmt.Errorf("stats: scan row: %w", err)
		}
		finished := status == "succeeded" || status == "failed" || status == "canceled"
		ev := created.Time
		if finished && updated.Valid {
			ev = updated.Time
		}
		if !created.Valid && !updated.Valid {
			continue
		}
		ev = ev.UTC()

		// last 24 hours (every status; queued/running count towards the total only)
		if !ev.Before(dayStart24h) && !ev.After(now) {
			s.Deploys24h.Total++
			switch status {
			case "succeeded":
				s.Deploys24h.Succeeded++
			case "failed":
				s.Deploys24h.Failed++
			case "canceled":
				s.Deploys24h.Canceled++
			}
			slot := int(ev.Sub(dayStart24h) / time.Hour)
			if slot > 23 {
				slot = 23
			}
			s.Deploys24h.Hourly[slot]++
		}

		if !finished {
			continue
		}
		local := ev.In(loc)
		switch {
		case !local.Before(winStart) && local.Before(todayStart.AddDate(0, 0, 1)):
			if i, ok := index[local.Format("2006-01-02")]; ok {
				switch status {
				case "succeeded":
					s.Daily[i].Succeeded++
					curOK++
				case "failed":
					s.Daily[i].Failed++
					curFail++
				case "canceled":
					s.Daily[i].Canceled++
				}
			}
			if rolledBack == 1 {
				s.Rollbacks++
			}
		case !local.Before(prevStart) && local.Before(winStart):
			switch status {
			case "succeeded":
				prevOK++
			case "failed":
				prevFail++
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("stats: iterate jobs: %w", err)
	}
	rows.Close()

	s.SuccessRate.Succeeded = curOK
	s.SuccessRate.Total = curOK + curFail
	s.SuccessRate.Rate = ratio(curOK, curOK+curFail)
	s.SuccessRate.PreviousRate = ratio(prevOK, prevOK+prevFail)

	sum, err := q.SummaryForApps(appIDs)
	if err != nil {
		return nil, err
	}
	s.Apps.Total, s.Apps.Enabled = sum.AppsTotal, sum.AppsEnabled
	s.Active.Running, s.Active.Queued = sum.Running, sum.Queued

	recent, err := q.db.Query(
		`SELECT id, app_id, tag, status, trigger_type, COALESCE(retry_of_job_id, ''), COALESCE(error_msg, ''), download_bytes, download_duration_ms, download_speed_bps, created_at, updated_at, rolled_back
		 FROM deploy_jobs WHERE 1 = 1`+jobWhere+` ORDER BY seq DESC LIMIT 10`, jobArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("stats: recent jobs: %w", err)
	}
	defer recent.Close()
	for recent.Next() {
		var j StatsJob
		var rb int
		if err := recent.Scan(&j.ID, &j.AppID, &j.Tag, &j.Status, &j.Trigger, &j.RetryOfJobID, &j.ErrorMsg, &j.DownloadBytes, &j.DownloadDurationMs, &j.DownloadSpeedBPS, &j.CreatedAt, &j.UpdatedAt, &rb); err != nil {
			return nil, fmt.Errorf("stats: scan recent job: %w", err)
		}
		j.RolledBack = rb == 1
		s.Recent = append(s.Recent, j)
	}
	if err := recent.Err(); err != nil {
		return nil, fmt.Errorf("stats: iterate recent jobs: %w", err)
	}
	return s, nil
}

// Summary holds the counts of the realtime summary topic (specs/002 FR-002): apps total and
// enabled, jobs running (in_progress or cancel_requested) and queued (pending).
type Summary struct {
	AppsTotal, AppsEnabled, Running, Queued int
}

// Summary computes the apps and active fields of GET /stats. The summary topic uses this
// same function, so the header and the dashboard never disagree.
func (q *DeployQueue) Summary() (Summary, error) {
	return q.SummaryForApps(nil)
}

// SummaryForApps is Summary counted over appIDs only (nil = every app).
func (q *DeployQueue) SummaryForApps(appIDs []string) (Summary, error) {
	var s Summary
	var enabled sql.NullInt64
	appWhere, appArgs := appIDFilter("id", appIDs)
	if err := q.db.QueryRow(`SELECT COUNT(*), SUM(enabled) FROM apps WHERE 1 = 1`+appWhere, appArgs...).Scan(&s.AppsTotal, &enabled); err != nil {
		return Summary{}, fmt.Errorf("stats: count apps: %w", err)
	}
	s.AppsEnabled = int(enabled.Int64)
	jobWhere, jobArgs := appIDFilter("app_id", appIDs)
	if err := q.db.QueryRow(
		`SELECT COALESCE(SUM(status IN ('in_progress', 'cancel_requested')), 0), COALESCE(SUM(status = 'pending'), 0) FROM deploy_jobs WHERE status IN ('pending', 'in_progress', 'cancel_requested')`+jobWhere, jobArgs...,
	).Scan(&s.Running, &s.Queued); err != nil {
		return Summary{}, fmt.Errorf("stats: count active jobs: %w", err)
	}
	return s, nil
}

// NextWindowExit returns when the next job leaves the rolling 24-hour window of Stats
// (Deploys24h): the earliest event time in the window plus 24 h, with the event time of
// Stats (updated_at for a finished job, created_at otherwise). false when the window is
// empty. The StatsClock of the stats topic arms its timer for it (specs/002 FR-003).
func (q *DeployQueue) NextWindowExit(now time.Time) (time.Time, bool, error) {
	now = now.UTC()
	since := now.Add(-24 * time.Hour)
	rows, err := q.db.Query(
		`SELECT status, created_at, updated_at FROM deploy_jobs WHERE created_at >= ? OR updated_at >= ?`,
		since.Format(statsTimeLayout), since.Format(statsTimeLayout),
	)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("stats: window exit: %w", err)
	}
	defer rows.Close()
	var oldest time.Time
	for rows.Next() {
		var status string
		var created, updated sql.NullTime
		if err := rows.Scan(&status, &created, &updated); err != nil {
			return time.Time{}, false, fmt.Errorf("stats: window exit: %w", err)
		}
		if !created.Valid && !updated.Valid {
			continue
		}
		ev := created.Time
		if (status == "succeeded" || status == "failed" || status == "canceled") && updated.Valid {
			ev = updated.Time
		}
		ev = ev.UTC()
		if ev.Before(since) || ev.After(now) {
			continue
		}
		if oldest.IsZero() || ev.Before(oldest) {
			oldest = ev
		}
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, false, fmt.Errorf("stats: window exit: %w", err)
	}
	if oldest.IsZero() {
		return time.Time{}, false, nil
	}
	return oldest.Add(24 * time.Hour), true, nil
}

func ratio(ok, total int) *float64 {
	if total == 0 {
		return nil
	}
	r := float64(ok) / float64(total)
	return &r
}
