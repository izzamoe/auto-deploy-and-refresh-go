package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ManifestPlanTTL is how long a manifest plan can be applied after it was made (FR-055).
const ManifestPlanTTL = 30 * time.Minute

// MaxManifestYAML is the largest manifest a plan may hold (64 KiB).
const MaxManifestYAML = 64 * 1024

var (
	// ErrManifestPlanNotFound is returned for an unknown (or already swept) plan id.
	ErrManifestPlanNotFound = errors.New("manifest plan not found")
	// ErrManifestPlanExpired is returned when the plan is older than ManifestPlanTTL.
	ErrManifestPlanExpired = errors.New("manifest plan expired")
	// ErrManifestPlanApplied is returned when the plan was applied already (a plan applies once).
	ErrManifestPlanApplied = errors.New("manifest plan already applied")
)

// ManifestPlan is one row of manifest_plans. ManifestYAML is the exact text that was planned
// (it never holds a secret value: the parser refuses one); ChangesJSON is the plan result.
type ManifestPlan struct {
	ID               string
	AppID            string // "" for a manifest that creates a new app
	ManifestYAML     string
	ChangesJSON      string
	StateFingerprint string
	CreatedByToken   string // "" when a session made the plan
	CreatedAt        time.Time
	ExpiresAt        time.Time
	AppliedAt        *time.Time
}

// ManifestPlanStore persists manifest plans.
type ManifestPlanStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewManifestPlanStore creates the table when it is missing (migration v4 is the source of the
// definition) and returns the store.
func NewManifestPlanStore(db *sql.DB) (*ManifestPlanStore, error) {
	if _, err := db.Exec(manifestPlansDDL); err != nil {
		return nil, fmt.Errorf("manifest_plan_store: init: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_manifest_plans_expires ON manifest_plans(expires_at)`); err != nil {
		return nil, fmt.Errorf("manifest_plan_store: init: %w", err)
	}
	return &ManifestPlanStore{db: db, now: time.Now}, nil
}

// SetClock replaces the clock the store reads (tests).
func (s *ManifestPlanStore) SetClock(now func() time.Time) { s.now = now }

// Create stores p as a new plan that expires ManifestPlanTTL from now and returns it with its
// id (16 random bytes, hex) and times set.
func (s *ManifestPlanStore) Create(p ManifestPlan) (*ManifestPlan, error) {
	if p.ManifestYAML == "" {
		return nil, errors.New("manifest plan: the manifest is empty")
	}
	if len(p.ManifestYAML) > MaxManifestYAML {
		return nil, fmt.Errorf("manifest plan: the manifest is larger than %d bytes", MaxManifestYAML)
	}
	id, err := generateJobID()
	if err != nil {
		return nil, err
	}
	created := s.now().UTC().Truncate(time.Second)
	p.ID = id
	p.CreatedAt = created
	p.ExpiresAt = created.Add(ManifestPlanTTL)
	p.AppliedAt = nil
	if _, err := s.db.Exec(
		`INSERT INTO manifest_plans (id, app_id, manifest_yaml, changes_json, state_fingerprint, created_by_token, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.AppID, p.ManifestYAML, p.ChangesJSON, p.StateFingerprint, p.CreatedByToken, dbTime(p.CreatedAt), dbTime(p.ExpiresAt),
	); err != nil {
		return nil, fmt.Errorf("manifest_plan_store: create: %w", err)
	}
	return &p, nil
}

// Get returns the plan. An unknown id gives ErrManifestPlanNotFound; a plan past its expiry
// gives ErrManifestPlanExpired.
func (s *ManifestPlanStore) Get(id string) (*ManifestPlan, error) {
	p, err := s.load(id)
	if err != nil {
		return nil, err
	}
	if !s.now().Before(p.ExpiresAt) {
		return nil, ErrManifestPlanExpired
	}
	return p, nil
}

func (s *ManifestPlanStore) load(id string) (*ManifestPlan, error) {
	var (
		p                ManifestPlan
		created, expires string
		applied          sql.NullString
	)
	err := s.db.QueryRow(
		`SELECT id, app_id, manifest_yaml, changes_json, state_fingerprint, created_by_token, created_at, expires_at, applied_at
		 FROM manifest_plans WHERE id = ?`, id,
	).Scan(&p.ID, &p.AppID, &p.ManifestYAML, &p.ChangesJSON, &p.StateFingerprint, &p.CreatedByToken, &created, &expires, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrManifestPlanNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("manifest_plan_store: get: %w", err)
	}
	if p.CreatedAt, err = parseDBTime(created); err != nil {
		return nil, err
	}
	if p.ExpiresAt, err = parseDBTime(expires); err != nil {
		return nil, err
	}
	if applied.Valid {
		t, err := parseDBTime(applied.String)
		if err != nil {
			return nil, err
		}
		p.AppliedAt = &t
	}
	return &p, nil
}

// MarkApplied records that the plan was applied. It succeeds once: the update only matches an
// unapplied, unexpired row, so of two concurrent applies exactly one wins. The loser gets
// ErrManifestPlanApplied (or ErrManifestPlanExpired / ErrManifestPlanNotFound).
func (s *ManifestPlanStore) MarkApplied(id string) error {
	now := s.now().UTC()
	res, err := s.db.Exec(
		`UPDATE manifest_plans SET applied_at = ? WHERE id = ? AND applied_at IS NULL AND expires_at > ?`,
		dbTime(now), id, dbTime(now),
	)
	if err != nil {
		return fmt.Errorf("manifest_plan_store: mark applied: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	p, err := s.load(id)
	if err != nil {
		return err
	}
	if p.AppliedAt != nil {
		return ErrManifestPlanApplied
	}
	return ErrManifestPlanExpired
}

// DeleteExpired removes plans that expired more than grace ago and returns how many.
func (s *ManifestPlanStore) DeleteExpired(grace time.Duration) (int, error) {
	res, err := s.db.Exec(`DELETE FROM manifest_plans WHERE expires_at <= ?`, dbTime(s.now().Add(-grace)))
	if err != nil {
		return 0, fmt.Errorf("manifest_plan_store: sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
