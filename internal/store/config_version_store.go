package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ConfigVersionRetention is how many versions of an app's config are kept (data-model 1.7).
const ConfigVersionRetention = 20

// ErrConfigVersionNotFound: no version with that id for that app.
var ErrConfigVersionNotFound = errors.New("config version not found")

// ConfigVersion is a snapshot of the configuration of an app that auto-deploy writes to the
// host: env variables (with their values; Q9: plaintext in the DB like app_env, never returned to
// a token), their secret flags and the arguments. Source says who made it: apply_config |
// unit_apply | manifest | revert.
type ConfigVersion struct {
	ID         int64
	AppID      string
	CreatedAt  string
	Env        []EnvVar
	Flags      map[string]bool
	Args       []string
	UnitSHA256 string
	Source     string
	JobID      string
}

// ConfigVersionStore keeps the app_config_versions table (003 K, FR-049, FR-050).
type ConfigVersionStore struct{ db *sql.DB }

// NewConfigVersionStore wraps db and makes sure the table exists (the v4 migration creates the
// same table; creating it here is idempotent).
func NewConfigVersionStore(db *sql.DB) (*ConfigVersionStore, error) {
	if _, err := db.Exec(appConfigVersionsDDL); err != nil {
		return nil, fmt.Errorf("config_version_store: create table: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_app_config_versions_app ON app_config_versions(app_id, id)`); err != nil {
		return nil, fmt.Errorf("config_version_store: create index: %w", err)
	}
	return &ConfigVersionStore{db: db}, nil
}

// Add stores a snapshot and returns its id; only the newest ConfigVersionRetention versions of
// the app are kept.
func (s *ConfigVersionStore) Add(v ConfigVersion) (int64, error) {
	envJSON, err := json.Marshal(nonNilEnv(v.Env))
	if err != nil {
		return 0, fmt.Errorf("config_version_store: encode env: %w", err)
	}
	flagsJSON, err := json.Marshal(nonNilFlags(v.Flags))
	if err != nil {
		return 0, fmt.Errorf("config_version_store: encode flags: %w", err)
	}
	argsJSON, err := json.Marshal(nonNilStrings(v.Args))
	if err != nil {
		return 0, fmt.Errorf("config_version_store: encode args: %w", err)
	}
	res, err := s.db.Exec(
		`INSERT INTO app_config_versions (app_id, env_json, flags_json, args_json, unit_sha256, source, job_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		v.AppID, string(envJSON), string(flagsJSON), string(argsJSON), v.UnitSHA256, v.Source, v.JobID)
	if err != nil {
		return 0, fmt.Errorf("config_version_store: add: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("config_version_store: add: %w", err)
	}
	if _, err := s.db.Exec(
		`DELETE FROM app_config_versions WHERE app_id = ? AND id NOT IN (SELECT id FROM app_config_versions WHERE app_id = ? ORDER BY id DESC LIMIT ?)`,
		v.AppID, v.AppID, ConfigVersionRetention); err != nil {
		return 0, fmt.Errorf("config_version_store: retention: %w", err)
	}
	return id, nil
}

const configVersionColumns = `id, app_id, created_at, env_json, flags_json, args_json, unit_sha256, source, job_id`

// Get returns one version of the app, or nil when there is none.
func (s *ConfigVersionStore) Get(appID string, id int64) (*ConfigVersion, error) {
	v, err := scanConfigVersion(s.db.QueryRow(`SELECT `+configVersionColumns+` FROM app_config_versions WHERE app_id = ? AND id = ?`, appID, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// List returns the versions of the app, newest first; limit <= 0 means all that are kept.
func (s *ConfigVersionStore) List(appID string, limit int) ([]ConfigVersion, error) {
	if limit <= 0 {
		limit = ConfigVersionRetention
	}
	rows, err := s.db.Query(`SELECT `+configVersionColumns+` FROM app_config_versions WHERE app_id = ? ORDER BY id DESC LIMIT ?`, appID, limit)
	if err != nil {
		return nil, fmt.Errorf("config_version_store: list: %w", err)
	}
	defer rows.Close()
	var out []ConfigVersion
	for rows.Next() {
		v, err := scanConfigVersion(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetJob records the job that applies the version.
func (s *ConfigVersionStore) SetJob(appID string, id int64, jobID string) error {
	return s.updateOne(appID, id, `UPDATE app_config_versions SET job_id = ? WHERE app_id = ? AND id = ?`, jobID)
}

// SetUnitSHA256 records the digest of the unit and env file the version wrote.
func (s *ConfigVersionStore) SetUnitSHA256(appID string, id int64, sha string) error {
	return s.updateOne(appID, id, `UPDATE app_config_versions SET unit_sha256 = ? WHERE app_id = ? AND id = ?`, sha)
}

func (s *ConfigVersionStore) updateOne(appID string, id int64, query, value string) error {
	res, err := s.db.Exec(query, value, appID, id)
	if err != nil {
		return fmt.Errorf("config_version_store: update: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConfigVersionNotFound
	}
	return nil
}

// Delete removes one version (an apply that never started).
func (s *ConfigVersionStore) Delete(appID string, id int64) error {
	if _, err := s.db.Exec(`DELETE FROM app_config_versions WHERE app_id = ? AND id = ?`, appID, id); err != nil {
		return fmt.Errorf("config_version_store: delete: %w", err)
	}
	return nil
}

func scanConfigVersion(scan func(dest ...any) error) (ConfigVersion, error) {
	var v ConfigVersion
	var envJSON, flagsJSON, argsJSON string
	if err := scan(&v.ID, &v.AppID, &v.CreatedAt, &envJSON, &flagsJSON, &argsJSON, &v.UnitSHA256, &v.Source, &v.JobID); err != nil {
		return ConfigVersion{}, err
	}
	if err := json.Unmarshal([]byte(envJSON), &v.Env); err != nil {
		return ConfigVersion{}, fmt.Errorf("config_version_store: decode env: %w", err)
	}
	if err := json.Unmarshal([]byte(flagsJSON), &v.Flags); err != nil {
		return ConfigVersion{}, fmt.Errorf("config_version_store: decode flags: %w", err)
	}
	if err := json.Unmarshal([]byte(argsJSON), &v.Args); err != nil {
		return ConfigVersion{}, fmt.Errorf("config_version_store: decode args: %w", err)
	}
	if len(v.Env) == 0 {
		v.Env = nil
	}
	if len(v.Flags) == 0 {
		v.Flags = nil
	}
	if len(v.Args) == 0 {
		v.Args = nil
	}
	return v, nil
}

func nonNilEnv(in []EnvVar) []EnvVar {
	if in == nil {
		return []EnvVar{}
	}
	return in
}

func nonNilFlags(in map[string]bool) map[string]bool {
	if in == nil {
		return map[string]bool{}
	}
	return in
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
