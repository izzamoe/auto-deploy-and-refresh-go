package ops

import (
	"errors"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Jobs reads jobs. A job of an app the caller may not see is ErrNotFound, never a 403
// (the existence of the job is not disclosed).
type Jobs struct {
	src  JobSource
	apps AppSource
}

// NewJobs builds the job operations.
func NewJobs(src JobSource, apps AppSource) *Jobs { return &Jobs{src: src, apps: apps} }

// JobView is a job with the name of its app.
type JobView struct {
	Detail  *store.JobDetail
	AppName string
}

// Get loads one job; allowed says whether the caller may see the app of the job.
func (j *Jobs) Get(jobID string, allowed func(appID string) bool) (*JobView, error) {
	d, err := j.src.GetJobDetail(jobID)
	if errors.Is(err, store.ErrJobNotFound) || (err == nil && allowed != nil && !allowed(d.AppID)) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	name := ""
	if a, err := j.apps.Get(d.AppID); err == nil && a != nil {
		name = a.Name
	}
	return &JobView{Detail: d, AppName: name}, nil
}
