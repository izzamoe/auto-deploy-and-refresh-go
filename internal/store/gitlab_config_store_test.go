package store

import "testing"

func newTestGitLabConfigStore(t *testing.T) *GitLabConfigStore {
	t.Helper()
	s, err := NewGitLabConfigStore(newTestDB(t))
	if err != nil {
		t.Fatalf("NewGitLabConfigStore: %v", err)
	}
	return s
}

func TestGitLabConfigStoreDefaultsWhenMissing(t *testing.T) {
	t.Parallel()
	cfg, err := newTestGitLabConfigStore(t).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cfg.BaseURL != "" || cfg.Token != "" {
		t.Errorf("unsaved config = %+v, want empty (caller falls back to env/default)", cfg)
	}
}

func TestGitLabConfigStoreSaveAndGet(t *testing.T) {
	t.Parallel()
	s := newTestGitLabConfigStore(t)
	if err := s.Save(GitLabConfig{BaseURL: "https://gitlab.example.com", Token: "glpat-example"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cfg, err := s.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cfg.BaseURL != "https://gitlab.example.com" || cfg.Token != "glpat-example" {
		t.Errorf("got %+v", cfg)
	}
	// Second save overwrites the single row; an empty base URL stays empty.
	if err := s.Save(GitLabConfig{Token: ""}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cfg, _ = s.Get()
	if cfg.BaseURL != "" || cfg.Token != "" {
		t.Errorf("after overwrite got %+v", cfg)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM gitlab_config`).Scan(&n); err != nil || n != 1 {
		t.Errorf("gitlab_config has %d rows (err %v), want 1", n, err)
	}
}
