package ops

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// Rollback queues a rollback to the previous release or to a tag that ran successfully before
// (003 H, FR-044). It decides from the job history and the release cache only: a rollback has to
// work when GitHub cannot be reached (SC-009). The job it queues has trigger=rollback and goes
// through the same health gate as any deploy.

// ErrRollbackTargetInvalid: the target is not a release that ran successfully on this app (or it
// is the one installed already, or there is no previous one). An adaptor answers 400
// rollback_target_invalid.
var ErrRollbackTargetInvalid = errors.New("rollback target is not a release that ran successfully")

// MaxRollbackReasonRunes bounds the free text the caller gives for the audit trail.
const MaxRollbackReasonRunes = 500

// RollbackQueue is the part of the deploy queue a rollback reads and writes.
type RollbackQueue interface {
	InstalledTag(appID string) (string, error)
	PreviousTag(appID string) (string, error)
	SucceededRelease(appID, tag string) (sha256 string, ok bool, err error)
	EnqueueRollback(appID, tag string) (string, error)
}

// RollbackCache is the release cache seen from a rollback: Open verifies the file and reports a
// miss for a missing or corrupted one.
type RollbackCache interface {
	Open(appID, tag string) (path, sha256 string, ok bool, err error)
}

// RollbackConfig wires a Rollback. Cache may be nil (the release is downloaded again).
type RollbackConfig struct {
	Apps  *store.AppStore
	Queue RollbackQueue
	Cache RollbackCache
}

// RollbackResult names the job and where the release will come from: "cache" or "download".
type RollbackResult struct {
	JobID  string
	Tag    string
	Source string
}

// Rollback is the service.
type Rollback struct{ cfg RollbackConfig }

// NewRollback builds the service.
func NewRollback(cfg RollbackConfig) *Rollback { return &Rollback{cfg: cfg} }

// Run queues the rollback of appID to target ("previous" or a tag). reason is required (it goes to
// the audit trail). Errors: *ValidationError, ErrNotFound, ErrAppDisabled, ErrRollbackTargetInvalid,
// and the queue's *store.DuplicateError / store.ErrQueueFull.
func (r *Rollback) Run(ctx context.Context, appID, target, reason string) (*RollbackResult, error) {
	var fields []FieldError
	target = strings.TrimSpace(target)
	switch {
	case target == "":
		fields = append(fields, FieldError{Field: "target", Message: "target is required: previous or a release tag"})
	case target != "previous":
		if err := store.ValidateTag(target); err != nil {
			fields = append(fields, FieldError{Field: "target", Message: "target is not a valid release tag"})
		}
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		fields = append(fields, FieldError{Field: "reason", Message: "reason is required"})
	} else if utf8.RuneCountInString(reason) > MaxRollbackReasonRunes {
		fields = append(fields, FieldError{Field: "reason", Message: "reason is at most 500 characters"})
	}
	if len(fields) > 0 {
		return nil, &ValidationError{Fields: fields}
	}

	app, err := r.cfg.Apps.Get(appID)
	if err != nil || app == nil {
		return nil, ErrNotFound
	}
	if !app.Enabled {
		return nil, ErrAppDisabled
	}

	installed, err := r.cfg.Queue.InstalledTag(appID)
	if err != nil {
		return nil, err
	}
	tag := target
	if target == "previous" {
		if tag, err = r.cfg.Queue.PreviousTag(appID); err != nil {
			return nil, err
		}
		if tag == "" {
			return nil, ErrRollbackTargetInvalid
		}
	}
	if tag == installed {
		return nil, ErrRollbackTargetInvalid
	}
	recorded, ok, err := r.cfg.Queue.SucceededRelease(appID, tag)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrRollbackTargetInvalid
	}

	source := "download"
	if r.cfg.Cache != nil {
		if _, sha, hit, _ := r.cfg.Cache.Open(appID, tag); hit && (recorded == "" || strings.EqualFold(sha, recorded)) {
			source = "cache"
		}
	}
	jobID, err := r.cfg.Queue.EnqueueRollback(appID, tag)
	if err != nil {
		return nil, err
	}
	return &RollbackResult{JobID: jobID, Tag: tag, Source: source}, nil
}
