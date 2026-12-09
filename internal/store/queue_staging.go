package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// ErrStagingNotPassed is returned for a deploy of an app with requireStagingPass whose staging
// app has not run the tag to a successful end (003 O, FR-057). The admin API answers 409
// staging_not_passed; /webhook answers 400 with the same code so its status enum stays.
var ErrStagingNotPassed = errors.New("staging_not_passed")

// StagingPassedSHA returns the artifact digest of the latest deploy of tag on the staging app
// that ran to the end: status succeeded (the soak is part of the job, so a crash in the soak
// window is a failed, rolled back job), not rolled back, and with the digest it verified. Only
// the jobs that deploy a release count (webhook, manual deploy, manual retry): a rollback or a
// config apply is not a deploy of the release. ok is false when there is none.
func (q *DeployQueue) StagingPassedSHA(stagingAppID, tag string) (sha string, ok bool, err error) {
	err = q.db.QueryRow(
		`SELECT artifact_sha256 FROM deploy_jobs
		 WHERE app_id = ? AND tag = ? AND status = 'succeeded' AND rolled_back = 0 AND artifact_sha256 != ''
		   AND trigger_type IN ('webhook', 'manual_deploy', 'manual_retry')
		 ORDER BY seq DESC LIMIT 1`,
		stagingAppID, tag).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("deploy_queue: staging pass of %q: %w", tag, err)
	}
	return sha, true, nil
}

// StagingGate is nil for an app without requireStagingPass, and for a tag the staging app has
// passed; otherwise ErrStagingNotPassed. A malformed tag is left to the enqueue to refuse
// (invalid_tag), so it never reads as a staging problem.
func (q *DeployQueue) StagingGate(app *App, tag string) error {
	if app == nil || !app.RequireStagingPass || app.StagingAppID == "" {
		return nil
	}
	if validateTag(tag) != nil {
		return nil
	}
	_, ok, err := q.StagingPassedSHA(app.StagingAppID, tag)
	if err != nil {
		return err
	}
	if !ok {
		return ErrStagingNotPassed
	}
	return nil
}
