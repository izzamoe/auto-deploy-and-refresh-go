package ops

import (
	"errors"
	"fmt"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// DeployQueue is the part of store.DeployQueue the deploy operations use.
type DeployQueue interface {
	EnqueueManualWithID(appID, tag string) (string, error)
	CreateRetryJob(originalJobID, appID, tag string) (string, error)
	GetJob(jobID string) (*store.JobRecord, error)
	StagingGate(app *store.App, tag string) error
}

// AppSource reads apps.
type AppSource interface {
	Get(id string) (*store.App, error)
}

// Deploy enqueues deploys. A failure is one of the sentinels (ErrNotFound, ErrAppDisabled)
// or one of the store's (ErrInvalidTag, ErrDuplicate with a *store.DuplicateError, ErrQueueFull).
type Deploy struct {
	apps  AppSource
	queue DeployQueue
}

// NewDeploy builds the deploy operations.
func NewDeploy(apps AppSource, queue DeployQueue) *Deploy {
	return &Deploy{apps: apps, queue: queue}
}

// Manual queues a manual deploy of tag for the app and returns the new job id.
func (d *Deploy) Manual(appID, tag string) (string, error) {
	app, err := d.apps.Get(appID)
	if err != nil || app == nil {
		return "", ErrNotFound
	}
	if !app.Enabled {
		return "", ErrAppDisabled
	}
	if tag == "" {
		return "", &ValidationError{Fields: []FieldError{{Message: "Tag is required"}}}
	}
	if err := checkPromotion(d.queue, app, tag); err != nil {
		return "", err
	}
	return d.queue.EnqueueManualWithID(appID, tag)
}

// Retry queues a retry of a past job. The job's app is returned with the new id.
func (d *Deploy) Retry(jobID string) (appID, retryJobID string, err error) {
	job, err := d.queue.GetJob(jobID)
	if err != nil {
		return "", "", ErrNotFound
	}
	app, err := d.apps.Get(job.AppID)
	if err != nil || app == nil {
		return job.AppID, "", ErrNotFound
	}
	if !app.Enabled {
		return app.ID, "", ErrAppDisabled
	}
	if err := checkPromotion(d.queue, app, job.Tag); err != nil {
		return app.ID, "", err
	}
	retryJobID, err = d.queue.CreateRetryJob(jobID, app.ID, job.Tag)
	if err != nil {
		return app.ID, "", fmt.Errorf("retry job %s: %w", jobID, err)
	}
	return app.ID, retryJobID, nil
}

// IsClientRefusal reports whether err is one the caller causes (not a server fault).
func IsClientRefusal(err error) bool {
	var ve *ValidationError
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrAppDisabled) ||
		errors.Is(err, store.ErrInvalidTag) || errors.Is(err, store.ErrDuplicate) ||
		errors.Is(err, store.ErrQueueFull) || errors.Is(err, ErrStagingNotPassed) || errors.As(err, &ve)
}
