package store

import (
	"testing"
)

// 003 E (FR-010, research R-E2): every env var of an app has a secret flag, kept in its own
// table (app_env_flags) so a v1.18.0 binary that rewrites app_env.vars cannot drop it. The
// default comes from the name; the owner can change it; the flag is persisted when written.

func newEnvFlagsStore(t *testing.T) *EnvFlagsStore {
	t.Helper()
	db := newHeadDB(t)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	s, err := NewEnvFlagsStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEnvFlags_DefaultFromName(t *testing.T) {
	for _, name := range []string{"GITHUB_TOKEN", "API_SECRET", "DB_PASSWORD", "PASSWD", "SSH_KEY", "SENTRY_DSN", "DATABASE_URL", "PRIVATE_PEM", "AWS_CREDENTIALS", "APP_HASH", "S3GW_TG_API_HASH", "bot_token"} {
		if !DefaultEnvSecret(name) {
			t.Errorf("%s: want secret by default", name)
		}
	}
	for _, name := range []string{"PORT", "LOG_LEVEL", "HOST", "APP_ID", "RUST_LOG"} {
		if DefaultEnvSecret(name) {
			t.Errorf("%s: want not secret by default", name)
		}
	}
}

func TestEnvFlags_EnsurePersistsDefaultsAndKeepsOverrides(t *testing.T) {
	s := newEnvFlagsStore(t)
	if err := s.Ensure("app-a", []string{"PORT", "BOT_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Flags("app-a")
	if err != nil {
		t.Fatal(err)
	}
	if got["PORT"] || !got["BOT_TOKEN"] || len(got) != 2 {
		t.Fatalf("flags after Ensure = %v, want PORT=false BOT_TOKEN=true", got)
	}
	// The owner marks PORT secret and BOT_TOKEN not secret; Ensure never overwrites that.
	if err := s.Set("app-a", "PORT", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("app-a", "BOT_TOKEN", false); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure("app-a", []string{"PORT", "BOT_TOKEN", "NEW_KEY"}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Flags("app-a")
	if !got["PORT"] || got["BOT_TOKEN"] || !got["NEW_KEY"] {
		t.Fatalf("flags = %v, want overrides kept and NEW_KEY defaulted to secret", got)
	}
	// Another app is separate.
	if other, _ := s.Flags("app-b"); len(other) != 0 {
		t.Fatalf("app-b flags = %v, want none", other)
	}
}

func TestEnvFlags_ResolveFallsBackToDefault(t *testing.T) {
	s := newEnvFlagsStore(t)
	if err := s.Set("app-a", "PORT", true); err != nil {
		t.Fatal(err)
	}
	got, err := s.Resolve("app-a", []string{"PORT", "API_KEY", "HOST"})
	if err != nil {
		t.Fatal(err)
	}
	if !got["PORT"] || !got["API_KEY"] || got["HOST"] {
		t.Fatalf("Resolve = %v, want PORT (stored) and API_KEY (default) secret, HOST not", got)
	}
}

func TestEnvFlags_DeleteApp(t *testing.T) {
	s := newEnvFlagsStore(t)
	if err := s.Ensure("app-a", []string{"BOT_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteApp("app-a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Flags("app-a"); len(got) != 0 {
		t.Fatalf("flags after DeleteApp = %v", got)
	}
}
