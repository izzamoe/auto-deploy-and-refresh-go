package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// installTriggersSQL are the triggers whose succeeded jobs put a release on the host (003
// data-model §2): the installed tag of an app is the tag of its newest such job.
const installTriggersSQL = `('webhook', 'manual_deploy', 'manual_retry', 'rollback')`

// InstalledTag is the tag of the newest succeeded job of the app that installs a release
// (webhook, manual deploy, manual retry or rollback); "" when there is none. A failed or
// canceled job, a job still running and a configuration-only job do not count.
func (q *DeployQueue) InstalledTag(appID string) (string, error) {
	var tag string
	err := q.db.QueryRow(
		`SELECT tag FROM deploy_jobs WHERE app_id = ? AND status = 'succeeded' AND trigger_type IN `+installTriggersSQL+` ORDER BY seq DESC LIMIT 1`, appID,
	).Scan(&tag)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("deploy_queue: installed tag: %w", err)
	}
	return tag, nil
}

// RecentDetails returns the newest jobs of the app (newest first) with their terminal
// columns, at most limit.
func (q *DeployQueue) RecentDetails(appID string, limit int) ([]JobDetail, error) {
	rows, err := q.db.Query(`SELECT id FROM deploy_jobs WHERE app_id = ? ORDER BY seq DESC LIMIT ?`, appID, limit)
	if err != nil {
		return nil, fmt.Errorf("deploy_queue: recent jobs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("deploy_queue: recent jobs: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close() // one connection: the cursor must be closed before the next query
	out := make([]JobDetail, 0, len(ids))
	for _, id := range ids {
		d, err := q.GetJobDetail(id)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, nil
}
