package store

import (
	"testing"
	"time"
)

// 003 B (FR-029a, data-model §1.4, R-B3): an Idempotency-Key is reserved per credential
// scope; the first request runs (in flight until completed), a repeat with the same
// request replays the stored answer, a repeat with another request is a conflict, a repeat
// while the first is still running is in flight, and a key expires after 24 hours.
func TestIdempotency_StoreLifecycle(t *testing.T) {
	db, _ := failureCodeDB(t)
	s := NewIdempotencyStore(db)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	const route = "POST /webhook"

	rec, err := s.Begin("app:a", "run-1", route, "sha-tag1")
	if err != nil || rec.State != IdemNew {
		t.Fatalf("first Begin = %+v %v, want new", rec, err)
	}
	if rec, _ := s.Begin("app:a", "run-1", route, "sha-tag1"); rec.State != IdemInFlight {
		t.Errorf("Begin while in flight = %+v, want in flight", rec)
	}
	if err := s.Complete("app:a", "run-1", 202, []byte(`{"status":"queued","jobId":"j1"}`)); err != nil {
		t.Fatal(err)
	}
	rec, _ = s.Begin("app:a", "run-1", route, "sha-tag1")
	if rec.State != IdemReplay || rec.StatusCode != 202 || string(rec.Response) != `{"status":"queued","jobId":"j1"}` {
		t.Errorf("replay = %+v (%s), want the stored 202", rec, rec.Response)
	}
	if rec, _ := s.Begin("app:a", "run-1", route, "sha-tag2"); rec.State != IdemConflict {
		t.Errorf("same key, other request = %+v, want conflict", rec)
	}
	if rec, _ := s.Begin("app:a", "run-1", "POST /admin/api/v1/apps/:id/deploy", "sha-tag1"); rec.State != IdemConflict {
		t.Errorf("same key, other route = %+v, want conflict", rec)
	}
	// Scoped per credential: another app's identical key is independent.
	if rec, _ := s.Begin("app:b", "run-1", route, "sha-tag1"); rec.State != IdemNew {
		t.Errorf("other scope = %+v, want new", rec)
	}
	// An abandoned request (5xx) frees the key.
	if err := s.Abandon("app:b", "run-1"); err != nil {
		t.Fatal(err)
	}
	if rec, _ := s.Begin("app:b", "run-1", route, "sha-tag1"); rec.State != IdemNew {
		t.Errorf("after Abandon = %+v, want new", rec)
	}
	// 24 h later the key is free again; Sweep removes old rows.
	now = now.Add(24*time.Hour + time.Second)
	if rec, _ := s.Begin("app:a", "run-1", route, "sha-tag2"); rec.State != IdemNew {
		t.Errorf("after 24 h = %+v, want new", rec)
	}
	n, err := s.Sweep(now.Add(-24 * time.Hour))
	if err != nil || n != 1 {
		t.Errorf("Sweep = %d %v, want the one expired row (app:b) removed", n, err)
	}
}
