package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// PreviousTag is the release a rollback goes back to by default (003 FR-044): the tag of the
// newest succeeded job that installs a release (webhook, manual deploy, manual retry, rollback)
// and is not the installed tag. "" when there is none. A release that only failed, even if the
// host went back to the old one afterwards, never counts.
func (q *DeployQueue) PreviousTag(appID string) (string, error) {
	installed, err := q.InstalledTag(appID)
	if err != nil {
		return "", err
	}
	var tag string
	err = q.db.QueryRow(
		`SELECT tag FROM deploy_jobs WHERE app_id = ? AND status = 'succeeded' AND trigger_type IN `+installTriggersSQL+` AND tag <> ? ORDER BY seq DESC LIMIT 1`,
		appID, installed).Scan(&tag)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("deploy_queue: previous tag: %w", err)
	}
	return tag, nil
}

// SucceededRelease says whether tag ran successfully before on the app and, if so, the sha256
// recorded by the newest such job ("" when it recorded none).
func (q *DeployQueue) SucceededRelease(appID, tag string) (sha256 string, ok bool, err error) {
	err = q.db.QueryRow(
		`SELECT COALESCE(artifact_sha256, '') FROM deploy_jobs WHERE app_id = ? AND tag = ? AND status = 'succeeded' AND trigger_type IN `+installTriggersSQL+` ORDER BY seq DESC LIMIT 1`,
		appID, tag).Scan(&sha256)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("deploy_queue: succeeded release: %w", err)
	}
	return sha256, true, nil
}

// EnqueueRollback queues a job with trigger rollback for tag and returns its id; a tag that is
// already pending or running is a *DuplicateError naming that job.
func (q *DeployQueue) EnqueueRollback(appID, tag string) (string, error) {
	return q.enqueue(appID, tag, "rollback")
}
