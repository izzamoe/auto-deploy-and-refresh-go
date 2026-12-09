package store

import (
	"database/sql"
	"fmt"
	"time"
)

// auditLogDDL and auditLogIndexes are the audit_log table of migration v3 (data-model
// §1.3); the store constructor runs the same statements so it also works before Migrate.
const auditLogDDL = `CREATE TABLE IF NOT EXISTS audit_log (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		actor_kind    TEXT NOT NULL,
		user_id       TEXT NOT NULL DEFAULT '',
		token_id      TEXT NOT NULL DEFAULT '',
		token_name    TEXT NOT NULL DEFAULT '',
		agent_name    TEXT NOT NULL DEFAULT '',
		agent_session TEXT NOT NULL DEFAULT '',
		event         TEXT NOT NULL,
		app_id        TEXT NOT NULL DEFAULT '',
		target        TEXT NOT NULL DEFAULT '',
		params_json   TEXT NOT NULL DEFAULT '{}',
		outcome       TEXT NOT NULL,
		failure_code  TEXT NOT NULL DEFAULT '',
		request_id    TEXT NOT NULL DEFAULT '',
		ip            TEXT NOT NULL DEFAULT '',
		proposal_id   TEXT NOT NULL DEFAULT ''
	)`

var auditLogIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_audit_log_at ON audit_log(at)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_log_app_at ON audit_log(app_id, at)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_log_token_at ON audit_log(token_id, at)`,
}

// AuditSweepBatch is how many rows one DELETE of Sweep removes (data-model §1.3): the
// single SQLite connection is never held for long.
const AuditSweepBatch = 5000

// Audit outcomes (FR-017).
const (
	AuditOK     = "ok"
	AuditDenied = "denied"
	AuditFailed = "failed"
)

// AuditEntry is one row of audit_log (003 FR-017): who (actor, user, token, informative
// agent headers), what (event, app, target, parameters without secret values), the
// outcome and its failure code, the request id, the client IP and the proposal.
type AuditEntry struct {
	ID           int64
	At           time.Time
	ActorKind    string // session | token | deploy_token | system | anonymous
	UserID       string
	TokenID      string
	TokenName    string
	AgentName    string
	AgentSession string
	Event        string
	AppID        string
	Target       string
	ParamsJSON   string
	Outcome      string // ok | denied | failed
	FailureCode  string
	RequestID    string
	IP           string
	ProposalID   string
}

// AuditFilter narrows List. AppIDs (non-nil) restricts the rows to those apps (a scoped
// reader, FR-004); From/To are inclusive bounds on At when set.
type AuditFilter struct {
	TokenID string
	AppID   string
	Event   string
	Outcome string
	From    time.Time
	To      time.Time
	AppIDs  []string
}

// AuditStore is the append-only audit log (research R-D1). Rows are never updated; Sweep
// removes rows by age only (retention, FR-020).
type AuditStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewAuditStore opens the store, creating the table when Migrate has not run yet.
func NewAuditStore(db *sql.DB) (*AuditStore, error) {
	for _, stmt := range append([]string{auditLogDDL}, auditLogIndexes...) {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("audit_store: ensure schema: %w", err)
		}
	}
	return &AuditStore{db: db, now: time.Now}, nil
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Check proves that a row can be written right now (FR-022 fail-closed probe): one insert
// inside a transaction that is rolled back.
func (s *AuditStore) Check() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("audit_store: check: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO audit_log (actor_kind, event, outcome) VALUES ('system', 'audit.check', 'ok')`); err != nil {
		return fmt.Errorf("audit_store: check: %w", err)
	}
	return nil
}

// Append writes e (At defaults to now) and sets e.ID.
func (s *AuditStore) Append(e *AuditEntry) error { return s.appendWith(s.db, e) }

// AppendTx writes e inside the caller's transaction, so the audit row and the change it
// describes commit together (R-D1).
func (s *AuditStore) AppendTx(tx *sql.Tx, e *AuditEntry) error { return s.appendWith(tx, e) }

func (s *AuditStore) appendWith(x execer, e *AuditEntry) error {
	if e.At.IsZero() {
		e.At = s.now()
	}
	e.At = e.At.UTC().Truncate(time.Second)
	if e.ParamsJSON == "" {
		e.ParamsJSON = "{}"
	}
	res, err := x.Exec(
		`INSERT INTO audit_log (at, actor_kind, user_id, token_id, token_name, agent_name, agent_session, event, app_id, target, params_json, outcome, failure_code, request_id, ip, proposal_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At.Format(sqliteTimeLayout), e.ActorKind, e.UserID, e.TokenID, e.TokenName, e.AgentName, e.AgentSession, e.Event, e.AppID, e.Target,
		e.ParamsJSON, e.Outcome, e.FailureCode, e.RequestID, e.IP, e.ProposalID)
	if err != nil {
		return fmt.Errorf("audit_store: append: %w", err)
	}
	if id, err := res.LastInsertId(); err == nil {
		e.ID = id
	}
	return nil
}

// List returns at most limit rows matching f, newest first, with id < cursor when
// cursor > 0. next is the cursor of the following page (0 when there is none).
func (s *AuditStore) List(f AuditFilter, cursor int64, limit int) (rows []AuditEntry, next int64, err error) {
	if limit <= 0 {
		limit = 50
	}
	var where []string
	var args []any
	add := func(cond string, v any) {
		where = append(where, cond)
		args = append(args, v)
	}
	if cursor > 0 {
		add("id < ?", cursor)
	}
	if f.TokenID != "" {
		add("token_id = ?", f.TokenID)
	}
	if f.AppID != "" {
		add("app_id = ?", f.AppID)
	}
	if f.Event != "" {
		add("event = ?", f.Event)
	}
	if f.Outcome != "" {
		add("outcome = ?", f.Outcome)
	}
	if !f.From.IsZero() {
		add("at >= ?", f.From.UTC().Format(sqliteTimeLayout))
	}
	if !f.To.IsZero() {
		add("at <= ?", f.To.UTC().Format(sqliteTimeLayout))
	}
	q := `SELECT id, CAST(at AS TEXT), actor_kind, user_id, token_id, token_name, agent_name, agent_session, event, app_id, target, params_json, outcome, failure_code, request_id, ip, proposal_id FROM audit_log WHERE 1 = 1`
	for _, w := range where {
		q += " AND " + w
	}
	appWhere, appArgs := appIDFilter("app_id", f.AppIDs)
	q += appWhere
	args = append(args, appArgs...)
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)

	r, err := s.db.Query(q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("audit_store: list: %w", err)
	}
	defer r.Close()
	for r.Next() {
		var e AuditEntry
		var at string
		if err := r.Scan(&e.ID, &at, &e.ActorKind, &e.UserID, &e.TokenID, &e.TokenName, &e.AgentName, &e.AgentSession, &e.Event, &e.AppID, &e.Target,
			&e.ParamsJSON, &e.Outcome, &e.FailureCode, &e.RequestID, &e.IP, &e.ProposalID); err != nil {
			return nil, 0, fmt.Errorf("audit_store: list: %w", err)
		}
		if e.At, err = parseDBTime(at); err != nil {
			return nil, 0, fmt.Errorf("audit_store: list: %w", err)
		}
		rows = append(rows, e)
	}
	if err := r.Err(); err != nil {
		return nil, 0, fmt.Errorf("audit_store: list: %w", err)
	}
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[len(rows)-1].ID
	}
	return rows, next, nil
}

// Sweep deletes the rows older than before, AuditSweepBatch at a time, and returns how
// many it removed (retention, FR-020).
func (s *AuditStore) Sweep(before time.Time) (int64, error) {
	cutoff := before.UTC().Format(sqliteTimeLayout)
	var total int64
	for {
		res, err := s.db.Exec(`DELETE FROM audit_log WHERE id IN (SELECT id FROM audit_log WHERE at < ? ORDER BY id LIMIT ?)`, cutoff, AuditSweepBatch)
		if err != nil {
			return total, fmt.Errorf("audit_store: sweep: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("audit_store: sweep: %w", err)
		}
		total += n
		if n < AuditSweepBatch {
			return total, nil
		}
	}
}
