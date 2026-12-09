package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Proposal statuses (contracts/proposals.md §2). Terminal: rejected, expired, executed, failed.
const (
	ProposalPending  = "pending"
	ProposalApproved = "approved"
	ProposalRejected = "rejected"
	ProposalExpired  = "expired"
	ProposalExecuted = "executed"
	ProposalFailed   = "failed"
)

// Proposal classes (data-model §1.6).
const (
	ProposalClassHigh    = "high"
	ProposalClassHighest = "highest"
)

// ErrProposalNotFound is returned for an unknown proposal id.
var ErrProposalNotFound = errors.New("proposal not found")

// ProposalStateError is returned when a transition lost: the proposal was not in the status
// the transition needs. Status is the status it has now.
type ProposalStateError struct{ Status string }

func (e *ProposalStateError) Error() string {
	return "proposal is " + e.Status
}

// Proposal is one row of proposals. The proposed secret value is not part of it: it is read
// only by SecretPayload and is cleared when the proposal reaches a terminal status.
type Proposal struct {
	ID               string
	Action           string
	AppID            string
	ParamsJSON       string
	SecretPayload    string // input to Create only; never filled by Get/List
	HasSecret        bool
	Reason           string
	ActionHash       string
	StateFingerprint string
	Class            string
	Status           string
	CreatedByToken   string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	DecidedByUser    string
	DecidedAt        *time.Time
	ReauthAt         *time.Time
	ExecutedAt       *time.Time
	ResultJSON       string
	FailureCode      string
}

// ProposalFilter selects proposals for List; empty fields do not filter.
type ProposalFilter struct {
	Status         string
	AppID          string
	AppIDs         []string // a scoped token's apps (nil = every app)
	CreatedByToken string
	Limit          int // 0 = 100
}

// ProposalStore persists proposals.
type ProposalStore struct{ db *sql.DB }

// NewProposalStore creates the table when it is missing (migration v4 is the source of the
// definition) and returns the store.
func NewProposalStore(db *sql.DB) (*ProposalStore, error) {
	for _, stmt := range []string{
		proposalsDDL,
		`CREATE INDEX IF NOT EXISTS idx_proposals_status ON proposals(status, expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_proposals_app ON proposals(app_id, created_at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("proposal_store: init: %w", err)
		}
	}
	return &ProposalStore{db: db}, nil
}

func dbTime(t time.Time) string { return t.UTC().Format(sqliteTimeLayout) }

// Create stores p as pending and sets p.ID (16 random bytes, hex). CreatedAt, ExpiresAt
// and the action fields come from p.
func (s *ProposalStore) Create(p *Proposal) error {
	id, err := generateJobID() // same 16-byte hex shape as job ids (data-model §1.6)
	if err != nil {
		return err
	}
	p.ID = id
	p.Status = ProposalPending
	_, err = s.db.Exec(
		`INSERT INTO proposals (id, action, app_id, params_json, secret_payload, reason, action_hash, state_fingerprint, class, status, created_by_token, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		p.ID, p.Action, p.AppID, p.ParamsJSON, p.SecretPayload, p.Reason, p.ActionHash, p.StateFingerprint, p.Class,
		p.CreatedByToken, dbTime(p.CreatedAt), dbTime(p.ExpiresAt),
	)
	if err != nil {
		return fmt.Errorf("proposal_store: create: %w", err)
	}
	return nil
}

const proposalColumns = `id, action, app_id, params_json, secret_payload <> '', reason, action_hash, state_fingerprint, class, status, created_by_token,
	CAST(created_at AS TEXT), CAST(expires_at AS TEXT), decided_by_user, CAST(decided_at AS TEXT), CAST(reauth_at AS TEXT), CAST(executed_at AS TEXT), result_json, failure_code`

func scanProposal(r rowScanner) (*Proposal, error) {
	var p Proposal
	var created, expires string
	var decided, reauth, executed sql.NullString
	var hasSecret int
	if err := r.Scan(&p.ID, &p.Action, &p.AppID, &p.ParamsJSON, &hasSecret, &p.Reason, &p.ActionHash, &p.StateFingerprint, &p.Class, &p.Status,
		&p.CreatedByToken, &created, &expires, &p.DecidedByUser, &decided, &reauth, &executed, &p.ResultJSON, &p.FailureCode); err != nil {
		return nil, err
	}
	p.HasSecret = hasSecret != 0
	var err error
	if p.CreatedAt, err = parseDBTime(created); err != nil {
		return nil, err
	}
	if p.ExpiresAt, err = parseDBTime(expires); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		src sql.NullString
		dst **time.Time
	}{{decided, &p.DecidedAt}, {reauth, &p.ReauthAt}, {executed, &p.ExecutedAt}} {
		if f.src.Valid && f.src.String != "" {
			v, err := parseDBTime(f.src.String)
			if err != nil {
				return nil, err
			}
			*f.dst = &v
		}
	}
	return &p, nil
}

// Get returns one proposal without its secret value.
func (s *ProposalStore) Get(id string) (*Proposal, error) {
	p, err := scanProposal(s.db.QueryRow(`SELECT `+proposalColumns+` FROM proposals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProposalNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("proposal_store: get: %w", err)
	}
	return p, nil
}

// SecretPayload is the proposed secret value of a live proposal; "" once it is terminal.
// It is the only reader: no API response, audit row or notification carries it.
func (s *ProposalStore) SecretPayload(id string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT secret_payload FROM proposals WHERE id = ?`, id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrProposalNotFound
	}
	return v, err
}

// List returns proposals matching f, newest first.
func (s *ProposalStore) List(f ProposalFilter) ([]Proposal, error) {
	var where []string
	var args []any
	if f.Status != "" {
		where, args = append(where, "status = ?"), append(args, f.Status)
	}
	if f.AppID != "" {
		where, args = append(where, "app_id = ?"), append(args, f.AppID)
	}
	if f.CreatedByToken != "" {
		where, args = append(where, "created_by_token = ?"), append(args, f.CreatedByToken)
	}
	if f.AppIDs != nil {
		if len(f.AppIDs) == 0 {
			return []Proposal{}, nil
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(f.AppIDs)), ",")
		where = append(where, "app_id IN ("+marks+")")
		for _, id := range f.AppIDs {
			args = append(args, id)
		}
	}
	q := `SELECT ` + proposalColumns + ` FROM proposals`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	q += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("proposal_store: list: %w", err)
	}
	defer rows.Close()
	out := []Proposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, fmt.Errorf("proposal_store: list: %w", err)
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// transition runs one UPDATE ... WHERE id = ? AND status IN (from...). It reports a
// *ProposalStateError (the current status) when the proposal was not in a source status,
// ErrProposalNotFound when it does not exist. set is the SET clause (with its args); the
// secret value is cleared by every transition into a terminal status.
func (s *ProposalStore) transition(id string, from []string, set string, setArgs ...any) error {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(from)), ",")
	args := append(append([]any{}, setArgs...), id)
	for _, f := range from {
		args = append(args, f)
	}
	res, err := s.db.Exec(`UPDATE proposals SET `+set+` WHERE id = ? AND status IN (`+marks+`)`, args...)
	if err != nil {
		return fmt.Errorf("proposal_store: transition: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	cur, err := s.Get(id)
	if err != nil {
		return err
	}
	return &ProposalStateError{Status: cur.Status}
}

// Approve moves pending -> approved. reauthAt is the time the owner re-entered the password
// (highest class), nil otherwise.
func (s *ProposalStore) Approve(id, userID string, reauthAt *time.Time, now time.Time) error {
	var reauth any
	if reauthAt != nil {
		reauth = dbTime(*reauthAt)
	}
	return s.transition(id, []string{ProposalPending},
		`status = 'approved', decided_by_user = ?, decided_at = ?, reauth_at = ?`, userID, dbTime(now), reauth)
}

// Reject moves pending -> rejected and clears the secret value.
func (s *ProposalStore) Reject(id, userID string, now time.Time) error {
	return s.transition(id, []string{ProposalPending},
		`status = 'rejected', decided_by_user = ?, decided_at = ?, secret_payload = ''`, userID, dbTime(now))
}

// Claim moves approved -> executed before the action runs, so a second execute loses
// (single use, FR-032), and clears the secret value. The caller reads SecretPayload first
// and applies that copy only when Claim succeeds: a crash after the claim loses the value
// (fail closed) instead of leaving it in the table.
func (s *ProposalStore) Claim(id string, now time.Time) error {
	return s.transition(id, []string{ProposalApproved}, `status = 'executed', executed_at = ?, secret_payload = ''`, dbTime(now))
}

// Finish records the outcome of a claimed proposal: failureCode "" keeps it executed with
// result; a failure code turns it into failed. The secret value is cleared either way.
func (s *ProposalStore) Finish(id, resultJSON, failureCode string) error {
	status := ProposalExecuted
	if failureCode != "" {
		status = ProposalFailed
	}
	return s.transition(id, []string{ProposalExecuted},
		`status = ?, result_json = ?, failure_code = ?, secret_payload = ''`, status, resultJSON, failureCode)
}

// Fail moves a live (pending or approved) proposal to failed without running it, e.g. the
// state changed since approval (proposal_stale). The secret value is cleared.
func (s *ProposalStore) Fail(id, failureCode string) error {
	return s.transition(id, []string{ProposalPending, ProposalApproved},
		`status = 'failed', failure_code = ?, secret_payload = ''`, failureCode)
}

// SweepExpired marks every pending or approved proposal whose TTL passed as expired,
// clears its secret value and returns the ids (for audit rows and notifications).
func (s *ProposalStore) SweepExpired(now time.Time) ([]string, error) {
	rows, err := s.db.Query(`UPDATE proposals SET status = 'expired', secret_payload = ''
		WHERE status IN ('pending', 'approved') AND expires_at < ? RETURNING id`, dbTime(now))
	if err != nil {
		return nil, fmt.Errorf("proposal_store: sweep: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
