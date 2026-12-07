package progress

import (
	"sync"
	"time"
)

// ProgressSnapshot is a read-only view of one deployment's progress.
// TotalBytes and Percent are -1 when the download size is unknown.
type ProgressSnapshot struct {
	AppID           string
	JobID           string
	Tag             string
	Phase           string
	DownloadedBytes int64
	TotalBytes      int64
	SpeedBPS        float64
	Percent         float64
	UpdatedAt       time.Time
	// Message is a structured warning code of the running deploy (003 NC-26, e.g.
	// "crashloop_check_skipped"); it is sent as the progress frame's message.
	Message string
}

type progressEntry struct {
	snapshot   ProgressSnapshot
	finishedAt time.Time
	// workPhase is the last phase before rollback/failed/succeeded and rollbackEntered
	// whether a rollback ran: Fail overwrites the visible phase, so the phase a job failed
	// in is kept here (003 NC-27, phase_at_end).
	workPhase       string
	rollbackEntered bool
}

// ProgressSink receives a copy of the latest progress state after tracker updates.
type ProgressSink interface {
	PublishProgress(ProgressSnapshot)
}

// ProgressTracker keeps one in-memory entry per app for the active deployment.
// Finished entries persist for graceWindow before Cleanup removes them.
type ProgressTracker struct {
	mu          sync.RWMutex
	entries     map[string]*progressEntry
	sink        ProgressSink
	graceWindow time.Duration
	now         func() time.Time
}

// NewProgressTracker creates a ProgressTracker with a 30-second grace window.
func NewProgressTracker() *ProgressTracker {
	return newProgressTrackerWithClock(30*time.Second, time.Now)
}

func newProgressTrackerWithClock(grace time.Duration, now func() time.Time) *ProgressTracker {
	return &ProgressTracker{
		entries:     make(map[string]*progressEntry),
		graceWindow: grace,
		now:         now,
	}
}

// SetProgressSink connects the tracker to a fanout-only progress sink.
func (pt *ProgressTracker) SetProgressSink(sink ProgressSink) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.sink = sink
}

// Start registers a new in-progress deployment for appID, overwriting any existing entry.
func (pt *ProgressTracker) Start(appID, jobID, tag string) {
	pt.mu.Lock()

	pt.entries[appID] = &progressEntry{
		workPhase: ProgressStageDownloading,
		snapshot: ProgressSnapshot{
			AppID:      appID,
			JobID:      jobID,
			Tag:        tag,
			Phase:      ProgressStageDownloading,
			TotalBytes: -1,
			Percent:    -1,
			UpdatedAt:  pt.now(),
		},
	}
	snapshot := pt.entries[appID].snapshot
	sink := pt.sink
	pt.mu.Unlock()
	publishProgress(sink, snapshot)
}

// mutate applies fn to the entry for appID under the lock, then publishes the
// resulting snapshot outside the lock. Missing entries are ignored.
func (pt *ProgressTracker) mutate(appID string, fn func(e *progressEntry)) {
	pt.mu.Lock()
	e, ok := pt.entries[appID]
	if !ok {
		pt.mu.Unlock()
		return
	}
	fn(e)
	snapshot := e.snapshot
	sink := pt.sink
	pt.mu.Unlock()
	publishProgress(sink, snapshot)
}

// Update sets the download progress for appID.
// total == -1 means unknown size; Percent will be set to -1 in that case.
func (pt *ProgressTracker) Update(appID string, downloaded, total int64, speedBPS float64) {
	pt.mutate(appID, func(e *progressEntry) {
		var pct float64
		if total > 0 {
			pct = float64(downloaded) / float64(total) * 100
		} else {
			pct = -1
			total = -1
		}
		e.snapshot.DownloadedBytes = downloaded
		e.snapshot.TotalBytes = total
		e.snapshot.SpeedBPS = speedBPS
		e.snapshot.Percent = pct
		e.snapshot.UpdatedAt = pt.now()
	})
}

// SetPhase updates the current non-terminal phase for appID.
// Missing entries are ignored.
func (pt *ProgressTracker) SetPhase(appID, phase string) {
	pt.mutate(appID, func(e *progressEntry) {
		e.snapshot.Phase = phase
		e.snapshot.UpdatedAt = pt.now()
		switch phase {
		case ProgressStageRollback:
			e.rollbackEntered = true
		case ProgressStageSucceeded, ProgressStageFailed:
		default:
			e.workPhase = phase
		}
	})
}

// PhaseAtEnd returns the phase job jobID of appID ended in: "succeeded" for a success,
// otherwise the last phase before a rollback or the failure (Fail shows "failed"), and
// whether a rollback ran. "" when the tracker does not hold that job.
func (pt *ProgressTracker) PhaseAtEnd(appID, jobID string) (phase string, rollbackEntered bool) {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	e, ok := pt.entries[appID]
	if !ok || e.snapshot.JobID != jobID {
		return "", false
	}
	if e.snapshot.Phase == ProgressStageSucceeded {
		return ProgressStageSucceeded, false
	}
	return e.workPhase, e.rollbackEntered
}

// Warn attaches a structured warning code to the running deployment of appID (it stays on
// the following snapshots of that deployment). Missing entries are ignored.
func (pt *ProgressTracker) Warn(appID, code string) {
	pt.mutate(appID, func(e *progressEntry) {
		e.snapshot.Message = code
		e.snapshot.UpdatedAt = pt.now()
	})
}

// Finish marks the deployment for appID as succeeded.
// The entry remains readable until Cleanup removes it after the grace window.
func (pt *ProgressTracker) Finish(appID string) {
	pt.mutate(appID, func(e *progressEntry) {
		e.snapshot.Phase = ProgressStageSucceeded
		e.snapshot.UpdatedAt = pt.now()
		e.finishedAt = pt.now()
	})
}

// Fail marks the deployment for appID as failed.
// The entry remains readable until Cleanup removes it after the grace window.
func (pt *ProgressTracker) Fail(appID string) {
	pt.mutate(appID, func(e *progressEntry) {
		e.snapshot.Phase = ProgressStageFailed
		e.snapshot.UpdatedAt = pt.now()
		e.finishedAt = pt.now()
	})
}

// FailIfActive marks the deployment for appID as failed unless it already
// reached a terminal phase (succeeded or failed). jobID must match the entry's
// job: if a newer deployment replaced the entry (Start overwrites), the call is
// a no-op. DeployArtifact defers it so every exit path (cancel checkpoints,
// early returns, panics) leaves a terminal entry that Cleanup can remove (B10).
func (pt *ProgressTracker) FailIfActive(appID, jobID string) {
	pt.mutate(appID, func(e *progressEntry) {
		if e.snapshot.JobID != jobID || !e.finishedAt.IsZero() {
			return
		}
		e.snapshot.Phase = ProgressStageFailed
		e.snapshot.UpdatedAt = pt.now()
		e.finishedAt = pt.now()
	})
}

func publishProgress(sink ProgressSink, snapshot ProgressSnapshot) {
	if sink == nil {
		return
	}
	sink.PublishProgress(snapshot)
}

// Snapshot returns the current progress for appID.
// Returns (nil, false) if no entry exists.
func (pt *ProgressTracker) Snapshot(appID string) (*ProgressSnapshot, bool) {
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	e, ok := pt.entries[appID]
	if !ok {
		return nil, false
	}
	cp := e.snapshot
	return &cp, true
}

// SnapshotAll returns a copy of all currently tracked entries.
func (pt *ProgressTracker) SnapshotAll() []ProgressSnapshot {
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	out := make([]ProgressSnapshot, 0, len(pt.entries))
	for _, e := range pt.entries {
		out = append(out, e.snapshot)
	}
	return out
}

// Cleanup removes entries whose grace window has elapsed since Finish or Fail was called.
// Active (not yet finished) entries are never removed.
func (pt *ProgressTracker) Cleanup() {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	now := pt.now()
	for appID, e := range pt.entries {
		if !e.finishedAt.IsZero() && now.Sub(e.finishedAt) >= pt.graceWindow {
			delete(pt.entries, appID)
		}
	}
}
