package store

import (
	"database/sql"
	"fmt"
	"regexp"
)

// appEnvFlagsDDL is the app_env_flags table of migration v3 (data-model §1.2); the store
// constructor runs the same statement so it also works before Migrate.
const appEnvFlagsDDL = `CREATE TABLE IF NOT EXISTS app_env_flags (
		app_id     TEXT NOT NULL,
		name       TEXT NOT NULL,
		secret     INTEGER NOT NULL DEFAULT 1,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (app_id, name)
	)`

// defaultSecretName is the FR-010 default: a variable whose name looks like a credential
// is secret (HASH from the live host: APP_HASH, S3GW_TG_API_HASH).
var defaultSecretName = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSW|KEY|DSN|DATABASE_URL|PRIVATE|CREDENTIAL|HASH)`)

// DefaultEnvSecret reports whether a variable is secret when nobody set its flag.
func DefaultEnvSecret(name string) bool { return defaultSecretName.MatchString(name) }

// EnvFlagsStore keeps the secret flag of every env var of an app (research R-E2). It is a
// separate table so a v1.18.0 binary rewriting app_env.vars never loses a flag.
type EnvFlagsStore struct{ db *sql.DB }

// NewEnvFlagsStore opens the store, creating the table when Migrate has not run yet.
func NewEnvFlagsStore(db *sql.DB) (*EnvFlagsStore, error) {
	if _, err := db.Exec(appEnvFlagsDDL); err != nil {
		return nil, fmt.Errorf("env_flags_store: ensure schema: %w", err)
	}
	return &EnvFlagsStore{db: db}, nil
}

// Flags returns the stored flags of an app (name -> secret).
func (s *EnvFlagsStore) Flags(appID string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT name, secret FROM app_env_flags WHERE app_id = ?`, appID)
	if err != nil {
		return nil, fmt.Errorf("env_flags_store: flags: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		var secret int
		if err := rows.Scan(&name, &secret); err != nil {
			return nil, fmt.Errorf("env_flags_store: flags: %w", err)
		}
		out[name] = secret != 0
	}
	return out, rows.Err()
}

// Resolve returns the effective flag of each name: the stored one, else the default.
func (s *EnvFlagsStore) Resolve(appID string, names []string) (map[string]bool, error) {
	stored, err := s.Flags(appID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		if v, ok := stored[n]; ok {
			out[n] = v
		} else {
			out[n] = DefaultEnvSecret(n)
		}
	}
	return out, nil
}

// Ensure persists the default flag of every name that has none yet (FR-010: the flag is
// fixed when the variable is written); existing flags are never changed.
func (s *EnvFlagsStore) Ensure(appID string, names []string) error {
	for _, n := range names {
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO app_env_flags (app_id, name, secret) VALUES (?, ?, ?)`, appID, n, boolInt(DefaultEnvSecret(n))); err != nil {
			return fmt.Errorf("env_flags_store: ensure: %w", err)
		}
	}
	return nil
}

// Set stores the owner's choice for one variable.
func (s *EnvFlagsStore) Set(appID, name string, secret bool) error {
	_, err := s.db.Exec(
		`INSERT INTO app_env_flags (app_id, name, secret, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT (app_id, name) DO UPDATE SET secret = excluded.secret, updated_at = CURRENT_TIMESTAMP`,
		appID, name, boolInt(secret))
	if err != nil {
		return fmt.Errorf("env_flags_store: set: %w", err)
	}
	return nil
}

// DeleteApp removes every flag of an app (the app was deleted).
func (s *EnvFlagsStore) DeleteApp(appID string) error {
	if _, err := s.db.Exec(`DELETE FROM app_env_flags WHERE app_id = ?`, appID); err != nil {
		return fmt.Errorf("env_flags_store: delete app: %w", err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
