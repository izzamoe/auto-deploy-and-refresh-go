package admission

import (
	"errors"

	"github.com/izzamoe/auto-deploy/internal/store"
)

type AdmissionOutcome string

const (
	OutcomeUnauthorized AdmissionOutcome = "unauthorized"
	OutcomeBadRequest   AdmissionOutcome = "bad_request"
	OutcomeDuplicate    AdmissionOutcome = "duplicate"
	OutcomeQueued       AdmissionOutcome = "queued"
	OutcomeOK           AdmissionOutcome = "ok"
	// OutcomeStagingNotPassed: the app requires the pass of its staging app for the tag
	// (003 O, FR-057); nothing was queued.
	OutcomeStagingNotPassed AdmissionOutcome = "staging_not_passed"
	OutcomeError            AdmissionOutcome = "error"
)

// ErrQueueFull is the Error of an OutcomeError caused by a full deploy queue; its text
// ("queue full") is part of the webhook contract (503 body).
var ErrQueueFull = errors.New("queue full")

type AdmissionResult struct {
	Outcome AdmissionOutcome
	App     *store.App
	Tag     string
	Error   error
	// JobID (003 FR-023): the new job for OutcomeQueued, the job already pending or
	// running for OutcomeDuplicate.
	JobID string
}

type AdmissionService struct {
	store *store.AppStore
	queue *store.DeployQueue
}

func NewAdmissionService(store *store.AppStore, queue *store.DeployQueue) *AdmissionService {
	return &AdmissionService{store: store, queue: queue}
}

// Admit resolves the bearer token to an app, validates the tag, and enqueues
// the deploy job. Returns a typed outcome for the caller to act on.
func (s *AdmissionService) Admit(bearerToken, tag string) AdmissionResult {
	app, err := s.resolveApp(bearerToken)
	if err != nil {
		return AdmissionResult{Outcome: OutcomeError, Error: err}
	}
	if app == nil {
		return AdmissionResult{Outcome: OutcomeUnauthorized}
	}

	if tag == "" {
		return AdmissionResult{Outcome: OutcomeBadRequest, App: app}
	}

	if err := s.queue.StagingGate(app, tag); err != nil {
		if errors.Is(err, store.ErrStagingNotPassed) {
			return AdmissionResult{Outcome: OutcomeStagingNotPassed, App: app, Tag: tag}
		}
		return AdmissionResult{Outcome: OutcomeError, App: app, Tag: tag, Error: err}
	}

	jobID, err := s.queue.EnqueueWithID(app.ID, tag)
	if err != nil {
		var dup *store.DuplicateError
		if errors.As(err, &dup) {
			return AdmissionResult{Outcome: OutcomeDuplicate, App: app, Tag: tag, JobID: dup.ActiveJobID}
		}
		if errors.Is(err, store.ErrDuplicate) {
			return AdmissionResult{Outcome: OutcomeDuplicate, App: app, Tag: tag}
		}
		if errors.Is(err, store.ErrInvalidTag) {
			return AdmissionResult{Outcome: OutcomeBadRequest, App: app, Tag: tag, Error: err}
		}
		if errors.Is(err, store.ErrQueueFull) {
			return AdmissionResult{Outcome: OutcomeError, App: app, Tag: tag, Error: ErrQueueFull}
		}
		return AdmissionResult{Outcome: OutcomeError, App: app, Tag: tag, Error: err}
	}

	return AdmissionResult{Outcome: OutcomeQueued, App: app, Tag: tag, JobID: jobID}
}

// Authenticate returns the id of the enabled app the webhook secret belongs to, "" for
// none (the webhook handler checks it before parsing the body, 003 NC-32).
func (s *AdmissionService) Authenticate(secret string) (string, error) {
	app, err := s.resolveApp(secret)
	if err != nil || app == nil {
		return "", err
	}
	return app.ID, nil
}

func (s *AdmissionService) resolveApp(bearerToken string) (*store.App, error) {
	hash := store.HashSecret(bearerToken)
	return s.store.GetBySecretHash(hash)
}
