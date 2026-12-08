package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ReleaseCacheEntry is one release file kept on disk for an app (003 H, FR-045, data-model 1.8).
type ReleaseCacheEntry struct {
	AppID      string
	Tag        string
	SHA256     string
	SizeBytes  int64
	Path       string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

// ReleaseCacheStore keeps the release_cache table: which files the cache holds, not the files.
type ReleaseCacheStore struct {
	db  *sql.DB
	now func() time.Time
}

// cacheTimeFormat is fixed width so that text order is time order.
const cacheTimeFormat = "2006-01-02T15:04:05.000000000Z"

// NewReleaseCacheStore wraps db and makes sure the table exists (the v3 migration creates the
// same table; creating it here is idempotent).
func NewReleaseCacheStore(db *sql.DB) (*ReleaseCacheStore, error) {
	if _, err := db.Exec(releaseCacheDDL); err != nil {
		return nil, fmt.Errorf("release_cache: create table: %w", err)
	}
	return &ReleaseCacheStore{db: db, now: time.Now}, nil
}

func (s *ReleaseCacheStore) stamp() string { return s.now().UTC().Format(cacheTimeFormat) }

// Put records the entry of (app, tag), replacing a previous one; it counts as a use.
func (s *ReleaseCacheStore) Put(e ReleaseCacheEntry) error {
	ts := s.stamp()
	_, err := s.db.Exec(`INSERT INTO release_cache (app_id, tag, sha256, size_bytes, path, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(app_id, tag) DO UPDATE SET sha256 = excluded.sha256, size_bytes = excluded.size_bytes,
			path = excluded.path, last_used_at = excluded.last_used_at`,
		e.AppID, e.Tag, e.SHA256, e.SizeBytes, e.Path, ts, ts)
	if err != nil {
		return fmt.Errorf("release_cache: put: %w", err)
	}
	return nil
}

// Get returns the entry of (app, tag), or nil when there is none.
func (s *ReleaseCacheStore) Get(appID, tag string) (*ReleaseCacheEntry, error) {
	row := s.db.QueryRow(`SELECT app_id, tag, sha256, size_bytes, path, created_at, last_used_at FROM release_cache WHERE app_id = ? AND tag = ?`, appID, tag)
	e, err := scanCacheEntry(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("release_cache: get: %w", err)
	}
	return e, nil
}

// Touch marks (app, tag) as just used.
func (s *ReleaseCacheStore) Touch(appID, tag string) error {
	if _, err := s.db.Exec(`UPDATE release_cache SET last_used_at = ? WHERE app_id = ? AND tag = ?`, s.stamp(), appID, tag); err != nil {
		return fmt.Errorf("release_cache: touch: %w", err)
	}
	return nil
}

// List returns the entries of the app, least recently used first.
func (s *ReleaseCacheStore) List(appID string) ([]ReleaseCacheEntry, error) {
	rows, err := s.db.Query(`SELECT app_id, tag, sha256, size_bytes, path, created_at, last_used_at FROM release_cache
		WHERE app_id = ? ORDER BY last_used_at ASC, rowid ASC`, appID)
	if err != nil {
		return nil, fmt.Errorf("release_cache: list: %w", err)
	}
	defer rows.Close()
	var out []ReleaseCacheEntry
	for rows.Next() {
		e, err := scanCacheEntry(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("release_cache: list: %w", err)
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// Delete removes the entry of (app, tag); an absent entry is not an error.
func (s *ReleaseCacheStore) Delete(appID, tag string) error {
	if _, err := s.db.Exec(`DELETE FROM release_cache WHERE app_id = ? AND tag = ?`, appID, tag); err != nil {
		return fmt.Errorf("release_cache: delete: %w", err)
	}
	return nil
}

// DeleteApp removes every entry of the app.
func (s *ReleaseCacheStore) DeleteApp(appID string) error {
	if _, err := s.db.Exec(`DELETE FROM release_cache WHERE app_id = ?`, appID); err != nil {
		return fmt.Errorf("release_cache: delete app: %w", err)
	}
	return nil
}

// PathRefs is how many entries of the app point at path (tags with equal content share a file).
func (s *ReleaseCacheStore) PathRefs(appID, path string) (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM release_cache WHERE app_id = ? AND path = ?`, appID, path).Scan(&n); err != nil {
		return 0, fmt.Errorf("release_cache: path refs: %w", err)
	}
	return n, nil
}

// Bytes is the disk the cache of the app uses; a file shared by several tags counts once.
func (s *ReleaseCacheStore) Bytes(appID string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(size_bytes), 0) FROM
		(SELECT path, MAX(size_bytes) AS size_bytes FROM release_cache WHERE app_id = ? GROUP BY path)`, appID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("release_cache: bytes: %w", err)
	}
	return n, nil
}

func scanCacheEntry(scan func(dest ...any) error) (*ReleaseCacheEntry, error) {
	var e ReleaseCacheEntry
	var created, used string
	if err := scan(&e.AppID, &e.Tag, &e.SHA256, &e.SizeBytes, &e.Path, &created, &used); err != nil {
		return nil, err
	}
	e.CreatedAt = parseCacheTime(created)
	e.LastUsedAt = parseCacheTime(used)
	return &e, nil
}

// parseCacheTime reads what stamp wrote; the default CURRENT_TIMESTAMP form is accepted too.
func parseCacheTime(s string) time.Time {
	for _, layout := range []string{cacheTimeFormat, "2006-01-02 15:04:05", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
