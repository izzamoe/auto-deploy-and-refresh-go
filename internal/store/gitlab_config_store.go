package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// gitlabConfigRowID is the literal primary key of the single config row stored in
// the gitlab_config table.
const gitlabConfigRowID = "config"

// DefaultGitLabBaseURL is the GitLab instance used when none is configured.
const DefaultGitLabBaseURL = "https://gitlab.com"

// GitLabConfig holds the settings used when calling the GitLab Releases API
// (specs/003): the instance base URL (gitlab.com or a self-managed host) and a
// personal/project/group access token with read_api scope for private projects.
type GitLabConfig struct {
	BaseURL string
	Token   string
}

// GitLabConfigStore persists a single row of GitLab API settings.
type GitLabConfigStore struct {
	db *sql.DB
}

// NewGitLabConfigStore creates the gitlab_config table if it does not exist yet (the
// same DDL as migration v2, so the store works before Migrate has run) and returns a
// store bound to db.
func NewGitLabConfigStore(db *sql.DB) (*GitLabConfigStore, error) {
	if _, err := db.Exec(gitlabConfigDDL); err != nil {
		return nil, fmt.Errorf("gitlab_config_store: create table: %w", err)
	}
	return &GitLabConfigStore{db: db}, nil
}

// Get returns the saved GitLab config. If none has been saved yet it returns an
// empty config (no base URL, no token) and no error, so callers never need to
// special-case sql.ErrNoRows. An empty BaseURL means "not configured here": the
// caller falls back to GITLAB_BASE_URL, then DefaultGitLabBaseURL.
func (s *GitLabConfigStore) Get() (*GitLabConfig, error) {
	var cfg GitLabConfig
	err := s.db.QueryRow(
		`SELECT base_url, token FROM gitlab_config WHERE id = ?`,
		gitlabConfigRowID,
	).Scan(&cfg.BaseURL, &cfg.Token)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &GitLabConfig{}, nil
		}
		return nil, fmt.Errorf("gitlab_config_store: get: %w", err)
	}
	return &cfg, nil
}

// Save upserts the single GitLab config row. An empty BaseURL is stored as is and
// keeps meaning "use the environment / default instance".
func (s *GitLabConfigStore) Save(cfg GitLabConfig) error {
	_, err := s.db.Exec(
		`INSERT INTO gitlab_config (id, base_url, token, updated_at)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(id) DO UPDATE SET
		   base_url = excluded.base_url,
		   token = excluded.token,
		   updated_at = CURRENT_TIMESTAMP`,
		gitlabConfigRowID, cfg.BaseURL, cfg.Token,
	)
	if err != nil {
		return fmt.Errorf("gitlab_config_store: save: %w", err)
	}
	return nil
}
