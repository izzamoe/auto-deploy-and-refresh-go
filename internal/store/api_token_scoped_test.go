package store

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// Scoped API tokens (003 C, FR-001, FR-007, NFR-014, research R-C3).

func newMigratedTokenStore(t *testing.T) *APITokenStore {
	t.Helper()
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	s, err := NewAPITokenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAPIToken_CreateScopedPersistsGrant(t *testing.T) {
	s := newMigratedTokenStore(t)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	exp := now.Add(30 * 24 * time.Hour)
	tok := &APIToken{
		ID: "t1", UserID: "u1", Name: "agent", TokenHash: "rawhash-1", Prefix: "abcdefgh",
		Kind: TokenKindScoped, Scopes: []string{"apps:read", "deploy"}, AppIDs: []string{"app-a"}, ExpiresAt: &exp,
		CreatedAt: now,
	}
	if err := s.Create(tok); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := s.FindActiveByHash("rawhash-1")
	if err != nil {
		t.Fatalf("FindActiveByHash: %v", err)
	}
	if got.Kind != TokenKindScoped || !reflect.DeepEqual(got.Scopes, []string{"apps:read", "deploy"}) || !reflect.DeepEqual(got.AppIDs, []string{"app-a"}) {
		t.Fatalf("grant = kind %q scopes %v apps %v", got.Kind, got.Scopes, got.AppIDs)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("ExpiresAt = %v, want %v", got.ExpiresAt, exp)
	}
	list, err := s.List("u1")
	if err != nil || len(list) != 1 || list[0].Kind != TokenKindScoped || list[0].ExpiresAt == nil {
		t.Fatalf("List = %+v, %v", list, err)
	}
	// expires_at is stored in the SQLite "YYYY-MM-DD HH:MM:SS" UTC format (LV-10).
	var raw string
	// CAST: the driver would turn a DATETIME column into time.Time on read.
	if err := s.db.QueryRow(`SELECT CAST(expires_at AS TEXT) FROM api_tokens WHERE id = 't1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != "2027-01-06 10:00:00" {
		t.Errorf("stored expires_at = %q, want 2027-01-06 10:00:00", raw)
	}
}

// A scoped token is stored as 'v2:'||sha256, so the v1.18.0 lookup (exact sha256)
// does not find it: a downgrade turns scoped tokens into 401, never into admin
// (R-C3, NFR-014).
func TestAPIToken_ScopedHashInvisibleToLegacyLookup(t *testing.T) {
	s := newMigratedTokenStore(t)
	exp := time.Now().Add(time.Hour)
	if err := s.Create(&APIToken{ID: "t1", UserID: "u1", Name: "agent", TokenHash: "rawhash-2", Prefix: "abcdefgh",
		Kind: TokenKindScoped, Scopes: []string{"apps:read"}, AppIDs: []string{"*"}, ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	// Verbatim v1.18.0 query (internal/store/api_token_store.go:82 at 2fcd5fc).
	rows := scanAll(t, s.db, `SELECT id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at FROM api_tokens WHERE token_hash = ? AND revoked_at IS NULL`, "rawhash-2")
	if len(rows) != 0 {
		t.Fatalf("v1.18.0 lookup found the scoped token: %v", rows)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT token_hash FROM api_tokens WHERE id = 't1'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "v2:rawhash-2" {
		t.Fatalf("stored hash = %q, want v2:rawhash-2", stored)
	}
	if _, err := s.FindActiveByHash("rawhash-2"); err != nil {
		t.Fatalf("the new binary must still find it: %v", err)
	}
}

// A token written by v1.18.0 (its INSERT) is legacy_full with access to every app.
func TestAPIToken_LegacyRowsAreLegacyFull(t *testing.T) {
	s := newMigratedTokenStore(t)
	mustExec(t, s.db, `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"old", "u1", "ci", "rawhash-3", "abcd1234", time.Now().UTC())
	got, err := s.FindActiveByHash("rawhash-3")
	if err != nil {
		t.Fatalf("FindActiveByHash: %v", err)
	}
	if got.Kind != TokenKindLegacyFull || got.ExpiresAt != nil || !reflect.DeepEqual(got.AppIDs, []string{"*"}) {
		t.Fatalf("legacy row = kind %q expires %v apps %v", got.Kind, got.ExpiresAt, got.AppIDs)
	}
	// Create without a kind keeps the legacy behaviour (plain sha256, legacy_full).
	if err := s.Create(&APIToken{ID: "t2", UserID: "u1", Name: "x", TokenHash: "rawhash-4", Prefix: "zzzzzzzz"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.FindActiveByHash("rawhash-4"); err != nil || got.Kind != TokenKindLegacyFull {
		t.Fatalf("default kind = %+v, %v", got, err)
	}
}

func TestAPIToken_ExpiredNotActive(t *testing.T) {
	s := newMigratedTokenStore(t)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	exp := now.Add(-time.Second)
	if err := s.Create(&APIToken{ID: "t1", UserID: "u1", Name: "agent", TokenHash: "rawhash-5", Prefix: "abcdefgh",
		Kind: TokenKindScoped, Scopes: []string{"apps:read"}, AppIDs: []string{"*"}, ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindActiveByHash("rawhash-5"); !errors.Is(err, ErrAPITokenExpired) {
		t.Fatalf("expired token: err = %v, want ErrAPITokenExpired", err)
	}
	// Still listed (the owner sees it as expired).
	if list, err := s.List("u1"); err != nil || len(list) != 1 {
		t.Fatalf("List = %v, %v", list, err)
	}
	// A scoped token without expires_at is invalid input.
	if err := s.Create(&APIToken{ID: "t2", UserID: "u1", Name: "bad", TokenHash: "rawhash-6", Prefix: "abcdefgh",
		Kind: TokenKindScoped, Scopes: []string{"apps:read"}, AppIDs: []string{"*"}}); err == nil {
		t.Fatal("scoped token without expiry was accepted")
	}
}
