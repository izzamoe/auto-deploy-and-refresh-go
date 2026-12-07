package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 003 B (FR-029a, data-model §1.4, R-B3): Idempotency-Key reservations, one row per
// (credential scope, key). A row is in flight (status_code 0) from Begin until Complete
// (the answer is stored) or Abandon (the key is freed); after IdempotencyTTL it is gone.

// IdempotencyTTL is how long a key is remembered (Q15: 24 h).
const IdempotencyTTL = 24 * time.Hour

// IdempotencyState is the outcome of Begin.
type IdempotencyState int

const (
	// IdemNew: the key is now reserved for this request; run it, then Complete or Abandon.
	IdemNew IdempotencyState = iota
	// IdemReplay: the same request already finished; answer StatusCode/Response again.
	IdemReplay
	// IdemInFlight: the same key is still running (409, retryable).
	IdemInFlight
	// IdemConflict: the key was used for another route or request body (422).
	IdemConflict
)

// IdempotencyRecord is what Begin found.
type IdempotencyRecord struct {
	State      IdempotencyState
	StatusCode int
	Response   []byte
}

// IdempotencyStore keeps the keys in idempotency_keys (migration v2).
type IdempotencyStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewIdempotencyStore builds the store.
func NewIdempotencyStore(db *sql.DB) *IdempotencyStore {
	return &IdempotencyStore{db: db, now: time.Now}
}

// SetClock replaces the clock (tests).
func (s *IdempotencyStore) SetClock(now func() time.Time) { s.now = now }

func idemTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

// Begin reserves (scope, key) for route and the request fingerprint, or reports what an
// earlier request with that key left. An expired row is replaced.
func (s *IdempotencyStore) Begin(scope, key, route, requestSHA string) (IdempotencyRecord, error) {
	now := s.now()
	tx, err := s.db.Begin()
	if err != nil {
		return IdempotencyRecord{}, err
	}
	defer tx.Rollback() // no-op after Commit
	var gotRoute, gotSHA, created string
	var status int
	var response string
	err = tx.QueryRow(`SELECT route, request_sha256, status_code, response_json, CAST(created_at AS TEXT)
	                     FROM idempotency_keys WHERE scope_key = ? AND idem_key = ?`, scope, key).
		Scan(&gotRoute, &gotSHA, &status, &response, &created)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return IdempotencyRecord{}, fmt.Errorf("idempotency: read: %w", err)
	}
	if found {
		if at, perr := parseDBTime(created); perr == nil && !at.After(now.Add(-IdempotencyTTL)) {
			if _, err := tx.Exec(`DELETE FROM idempotency_keys WHERE scope_key = ? AND idem_key = ?`, scope, key); err != nil {
				return IdempotencyRecord{}, fmt.Errorf("idempotency: expire: %w", err)
			}
			found = false
		}
	}
	if found {
		switch {
		case gotRoute != route || gotSHA != requestSHA:
			return IdempotencyRecord{State: IdemConflict}, nil
		case status == 0:
			return IdempotencyRecord{State: IdemInFlight}, nil
		default:
			return IdempotencyRecord{State: IdemReplay, StatusCode: status, Response: []byte(response)}, nil
		}
	}
	if _, err := tx.Exec(`INSERT INTO idempotency_keys (scope_key, idem_key, route, request_sha256, status_code, response_json, created_at)
	                      VALUES (?, ?, ?, ?, 0, '', ?)`, scope, key, route, requestSHA, idemTime(now)); err != nil {
		return IdempotencyRecord{}, fmt.Errorf("idempotency: reserve: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return IdempotencyRecord{}, err
	}
	return IdempotencyRecord{State: IdemNew}, nil
}

// Complete stores the answer of the reserved request.
func (s *IdempotencyStore) Complete(scope, key string, status int, response []byte) error {
	_, err := s.db.Exec(`UPDATE idempotency_keys SET status_code = ?, response_json = ? WHERE scope_key = ? AND idem_key = ?`,
		status, string(response), scope, key)
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	return nil
}

// Abandon frees a reserved key (the request failed in a way worth retrying).
func (s *IdempotencyStore) Abandon(scope, key string) error {
	_, err := s.db.Exec(`DELETE FROM idempotency_keys WHERE scope_key = ? AND idem_key = ? AND status_code = 0`, scope, key)
	return err
}

// Sweep deletes keys created before the given time; it returns how many were removed.
func (s *IdempotencyStore) Sweep(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM idempotency_keys WHERE created_at < ?`, idemTime(before))
	if err != nil {
		return 0, fmt.Errorf("idempotency: sweep: %w", err)
	}
	return res.RowsAffected()
}
