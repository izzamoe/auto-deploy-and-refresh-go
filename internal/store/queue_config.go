package store

// EnqueueConfig queues a job with trigger config (003 K, FR-049, R-K1): the atomic apply of an
// app's env/args. It takes its turn in the same per-app queue as a deploy, so the two never run
// at once. tag names the config version it applies ("config-<version id>"); a tag that is
// already pending or running is a *DuplicateError naming that job.
func (q *DeployQueue) EnqueueConfig(appID, tag string) (string, error) {
	return q.enqueue(appID, tag, "config")
}
