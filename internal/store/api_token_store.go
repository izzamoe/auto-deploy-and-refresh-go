package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrAPITokenNotFound is returned when no active token matches.
var ErrAPITokenNotFound = errors.New("api token not found")

// ErrAPITokenExpired is returned by FindActiveByHash for a token whose expires_at has
// passed (FR-008: the API answers 401 token_expired, not a generic 401).
var ErrAPITokenExpired = errors.New("api token expired")

// Token kinds (data-model §1.1). legacy_full is every token created before 003 and
// keeps the v1.18.0 behaviour; scoped tokens carry scopes, app ids and an expiry.
const (
	TokenKindLegacyFull = "legacy_full"
	TokenKindScoped     = "scoped"
)

// ScopedTokenHashPrefix prefixes token_hash of scoped tokens (research R-C3): the
// v1.18.0 binary looks a token up by its plain sha256, so after a downgrade a scoped
// token is unknown (401) instead of becoming a full admin token (NFR-014).
const ScopedTokenHashPrefix = "v2:"

// sqliteTimeLayout is how 003 stores new timestamps: SQLite CURRENT_TIMESTAMP format,
// UTC (LV-10).
const sqliteTimeLayout = "2006-01-02 15:04:05"

// APIToken is one row of api_tokens (data-model §1.3, §1.1 v2). Only the sha256 of
// the full token is stored; the full value is shown once, at creation.
type APIToken struct {
	ID         string
	UserID     string
	Name       string
	TokenHash  string // plain sha256 hex of the token (without the v2: prefix)
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	// v2 (003): Kind is TokenKindLegacyFull or TokenKindScoped; Scopes and AppIDs
	// only restrict scoped tokens (AppIDs ["*"] = every app); ExpiresAt is set for
	// scoped tokens and nil for legacy ones.
	Kind      string
	Scopes    []string
	AppIDs    []string
	ExpiresAt *time.Time
}

// IsScoped reports whether the token is restricted by scopes/apps.
func (t *APIToken) IsScoped() bool { return t.Kind == TokenKindScoped }

// Expired reports whether the token has an expiry at or before now.
func (t *APIToken) Expired(now time.Time) bool {
	return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

// APITokenStore persists api_tokens rows.
type APITokenStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewAPITokenStore opens the token store, creating the table when Migrate has not
// run yet (same DDL as migration v1) and the v2 token columns (the definitions of
// migration v2, so a store built on a database that Migrate has not touched still
// works; Migrate then finds them present).
func NewAPITokenStore(db *sql.DB) (*APITokenStore, error) {
	if _, err := db.Exec(apiTokensDDL); err != nil {
		return nil, fmt.Errorf("api_token_store: ensure schema: %w", err)
	}
	if err := ensureColumns(db, "api_tokens"); err != nil {
		return nil, fmt.Errorf("api_token_store: ensure schema: %w", err)
	}
	return &APITokenStore{db: db, now: time.Now}, nil
}

// NewAPITokenID returns a fresh 16-byte hex token ID.
func NewAPITokenID() (string, error) { return generateID() }

// Create inserts a token row. t.ID must be set; CreatedAt defaults to now and Kind to
// legacy_full. A scoped token needs scopes, app ids and an expiry, and is stored with
// the v2: hash prefix.
func (s *APITokenStore) Create(t *APIToken) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = s.now().UTC()
	}
	if t.Kind == "" {
		t.Kind = TokenKindLegacyFull
	}
	storedHash := t.TokenHash
	var expires any
	switch t.Kind {
	case TokenKindLegacyFull:
		if t.AppIDs == nil {
			t.AppIDs = []string{"*"}
		}
		if t.Scopes == nil {
			t.Scopes = []string{}
		}
	case TokenKindScoped:
		if len(t.Scopes) == 0 || len(t.AppIDs) == 0 || t.ExpiresAt == nil {
			return fmt.Errorf("api_token_store: create: a scoped token needs scopes, app ids and an expiry")
		}
		storedHash = ScopedTokenHashPrefix + t.TokenHash
		expires = t.ExpiresAt.UTC().Format(sqliteTimeLayout)
	default:
		return fmt.Errorf("api_token_store: create: unknown token kind %q", t.Kind)
	}
	scopes, err := json.Marshal(t.Scopes)
	if err != nil {
		return fmt.Errorf("api_token_store: create: %w", err)
	}
	appIDs, err := json.Marshal(t.AppIDs)
	if err != nil {
		return fmt.Errorf("api_token_store: create: %w", err)
	}
	_, err = s.db.Exec(
		`INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at, kind, scopes, app_ids, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Name, storedHash, t.Prefix, t.CreatedAt.UTC(), t.Kind, string(scopes), string(appIDs), expires,
	)
	if err != nil {
		return fmt.Errorf("api_token_store: create: %w", err)
	}
	return nil
}

const apiTokenColumns = `id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at, kind, scopes, app_ids, expires_at`

// List returns the user's tokens (revoked and expired ones included), newest first.
func (s *APITokenStore) List(userID string) ([]APIToken, error) {
	rows, err := s.db.Query(`SELECT `+apiTokenColumns+` FROM api_tokens WHERE user_id = ? ORDER BY created_at DESC, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("api_token_store: list: %w", err)
	}
	defer rows.Close()
	out := []APIToken{}
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, fmt.Errorf("api_token_store: list scan: %w", err)
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("api_token_store: list: %w", err)
	}
	return out, nil
}

// FindActiveByHash returns the non-revoked token whose sha256 hex is hash (stored
// plain for legacy tokens, with the v2: prefix for scoped ones). Unknown or revoked:
// ErrAPITokenNotFound; past its expiry: ErrAPITokenExpired.
func (s *APITokenStore) FindActiveByHash(hash string) (*APIToken, error) {
	row := s.db.QueryRow(`SELECT `+apiTokenColumns+` FROM api_tokens WHERE token_hash IN (?, ?) AND revoked_at IS NULL`, hash, ScopedTokenHashPrefix+hash)
	t, err := scanAPIToken(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAPITokenNotFound
		}
		return nil, fmt.Errorf("api_token_store: find: %w", err)
	}
	if t.Expired(s.now()) {
		return nil, ErrAPITokenExpired
	}
	return t, nil
}

// MarkUsed records last_used_at.
func (s *APITokenStore) MarkUsed(id string, at time.Time) error {
	if _, err := s.db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, at.UTC(), id); err != nil {
		return fmt.Errorf("api_token_store: mark used: %w", err)
	}
	return nil
}

// Revoke revokes the user's token. A token that does not exist or belongs to
// someone else is ErrAPITokenNotFound; revoking twice keeps the first timestamp.
func (s *APITokenStore) Revoke(userID, id string, at time.Time) error {
	res, err := s.db.Exec(
		`UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ? AND user_id = ?`,
		at.UTC(), id, userID,
	)
	if err != nil {
		return fmt.Errorf("api_token_store: revoke: %w", err)
	}
	return requireAffected(res, ErrAPITokenNotFound)
}

func scanAPIToken(r rowScanner) (*APIToken, error) {
	var (
		t         APIToken
		lastUsed  sql.NullTime
		revokedAt sql.NullTime
		scopes    string
		appIDs    string
		expiresAt sql.NullString
	)
	if err := r.Scan(&t.ID, &t.UserID, &t.Name, &t.TokenHash, &t.Prefix, &t.CreatedAt, &lastUsed, &revokedAt, &t.Kind, &scopes, &appIDs, &expiresAt); err != nil {
		return nil, err
	}
	t.TokenHash = trimScopedPrefix(t.TokenHash)
	if lastUsed.Valid {
		v := lastUsed.Time
		t.LastUsedAt = &v
	}
	if revokedAt.Valid {
		v := revokedAt.Time
		t.RevokedAt = &v
	}
	if err := json.Unmarshal([]byte(scopes), &t.Scopes); err != nil {
		return nil, fmt.Errorf("token %s: scopes: %w", t.ID, err)
	}
	if err := json.Unmarshal([]byte(appIDs), &t.AppIDs); err != nil {
		return nil, fmt.Errorf("token %s: app_ids: %w", t.ID, err)
	}
	if expiresAt.Valid && expiresAt.String != "" {
		v, err := parseDBTime(expiresAt.String)
		if err != nil {
			return nil, fmt.Errorf("token %s: expires_at: %w", t.ID, err)
		}
		t.ExpiresAt = &v
	}
	if t.Kind != TokenKindScoped {
		// Anything that is not scoped behaves as v1.18.0 did (fail-safe default).
		t.Kind = TokenKindLegacyFull
	}
	return &t, nil
}

func trimScopedPrefix(h string) string {
	if len(h) > len(ScopedTokenHashPrefix) && h[:len(ScopedTokenHashPrefix)] == ScopedTokenHashPrefix {
		return h[len(ScopedTokenHashPrefix):]
	}
	return h
}

// parseDBTime reads a DATETIME written as text by SQLite (CURRENT_TIMESTAMP) or by 003
// stores, always UTC.
func parseDBTime(s string) (time.Time, error) {
	for _, layout := range []string{sqliteTimeLayout, "2006-01-02T15:04:05Z", time.RFC3339Nano} {
		if v, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return v.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised time %q", s)
}
