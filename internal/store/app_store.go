package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/izzamoe/auto-deploy/internal/config"
	"github.com/izzamoe/auto-deploy/internal/progress"
	"modernc.org/sqlite"
)

var ErrDuplicateApp = errors.New("duplicate app: uniqueness constraint violated")
var ErrActiveDeployExists = errors.New("active deploy in progress")

// ErrInvalidAppInput is returned by Create/Update when the configured input validator
// (SetInputValidator) rejects binaryPath, serviceName, githubRepo or artifactName.
var ErrInvalidAppInput = errors.New("invalid app input")

// ErrInvalidAppConfig is returned by CreateWithConfig when an environment variable or a
// command-line argument is invalid; nothing was written.
var ErrInvalidAppConfig = errors.New("invalid app configuration")

// AppInputValidator judges the deployment-critical fields of an app (FR-040) and its
// release provider (specs/003). It is injected by main (deploy.ValidateAppInput)
// because package deploy imports store. provider is already normalized ("github" or
// whatever non-empty value the caller supplied); githubRepo is the repo path.
type AppInputValidator func(provider, binaryPath, serviceName, githubRepo, artifactName string) error

// Release providers an app can be deployed from (specs/003). The value is stored in
// apps.provider; an empty value is read and written as ProviderGitHub.
const (
	ProviderGitHub = "github"
	ProviderGitLab = "gitlab"
)

// NormalizeProvider maps the empty provider to ProviderGitHub (the pre-003
// behaviour) and returns any other value unchanged for the validator to judge.
func NormalizeProvider(p string) string {
	if p == "" {
		return ProviderGitHub
	}
	return p
}

const sqliteConstraintUnique = 2067 // SQLITE_CONSTRAINT_UNIQUE

type AppWithLastDeploy struct {
	App
	LastDeployTag        string
	LastDeployStatus     string
	LastDeployTime       *time.Time
	LastJobID            string
	LastJobStatus        string
	LastDownloadBytes    int64
	LastDownloadSpeedBPS float64
	LiveProgress         *progress.ProgressSnapshot
}

type App struct {
	ID                string
	Name              string
	WebhookSecretHash string
	BinaryPath        string
	ServiceName       string
	// GithubRepo is the provider's repo path (column github_repo, kept for backward
	// compatibility — no rename, no data migration): "owner/repo" for GitHub, the
	// project path "group[/subgroup...]/project" for GitLab.
	GithubRepo   string
	ArtifactName string
	// Provider is the release provider the artifact is resolved from: ProviderGitHub
	// (default, also for every row written before migration v2) or ProviderGitLab.
	Provider  string
	Enabled   bool
	CreatedAt time.Time
	UpdatedAt time.Time
	// Per-app deploy settings (FR-042, FR-045, FR-047); the zero values are the
	// pre-hardening behavior (root, no hardening, no HTTP health URL, digest optional).
	RunAsUser     string
	Hardening     bool
	HealthURL     string
	RequireDigest bool
	// Phase-3 deploy policy (FR-053, FR-057): the health gate's startup timeout and
	// soak window, and the staging app a deploy must have passed first. Defaults are
	// the v1.18.0 behavior (30 s gate, no soak, no staging requirement).
	StartupTimeoutSec  int
	SoakSec            int
	StagingAppID       string
	RequireStagingPass bool
	// EnvVars holds environment variables injected into the generated systemd
	// unit for this app. It is NOT persisted by AppStore — it is stored
	// separately (AppEnvStore) and populated on demand by callers that render
	// the service unit. Empty unless explicitly loaded.
	EnvVars []EnvVar
	// Args holds the command-line arguments appended to ExecStart after the
	// binary path in the generated systemd unit. Like EnvVars it is NOT
	// persisted by AppStore — it lives in AppArgsStore and is populated on
	// demand by callers that render the service unit. Empty unless loaded.
	Args []string
}

// EnvVar is a single environment variable for an app's service.
type EnvVar struct {
	Name  string
	Value string
}

type AppStore struct {
	db *sql.DB
	// secretHashCache is an immutable snapshot of every enabled app keyed by
	// webhook_secret_hash. It serves GetBySecretHash — the webhook hot path —
	// straight from memory, avoiding a SQLite query (and its SQL re-parse +
	// row allocations) on every request. nil means "not loaded"; the snapshot
	// is rebuilt lazily on the next read and dropped (invalidated) by any write
	// that could change which apps are enabled or their secret hashes.
	secretHashCache atomic.Pointer[map[string]App]
	// secretHashCacheMu serializes rebuilds against invalidations so a rebuild
	// that raced a concurrent write can never publish a pre-write snapshot over
	// that write's invalidation (double-checked locking; reads that hit the
	// cache never touch the mutex).
	secretHashCacheMu sync.Mutex
	// onJobsDeleted, when set, is called after Delete removes an app's
	// deploy_jobs rows so the DeployQueue can drop its active-jobs cache.
	// Wired in main via SetJobsDeletedHook; nil in tests that don't need it.
	onJobsDeleted func()
	// inputValidator, when set, is the store-level backstop of FR-040: Create and
	// Update refuse invalid binaryPath/serviceName/githubRepo/artifactName even when a
	// caller skipped the API validation. nil (tests) = no check.
	inputValidator AppInputValidator
	// testHookAfterQuery, when set, is invoked inside loadSecretHashCache after
	// the DB query but before the snapshot is published. Test-only seam to
	// deterministically drive the rebuild-vs-invalidate interleaving; nil (and
	// therefore free) in production.
	testHookAfterQuery func()
}

// SetJobsDeletedHook registers a callback invoked after Delete commits a
// removal of deploy_jobs rows (Delete bypasses DeployQueue, so the queue's
// IsDuplicate cache must be invalidated through this hook).
func (s *AppStore) SetJobsDeletedHook(hook func()) {
	s.onJobsDeleted = hook
}

// SetInputValidator installs the FR-040 backstop used by Create and Update.
func (s *AppStore) SetInputValidator(v AppInputValidator) { s.inputValidator = v }

func (s *AppStore) checkInput(provider, binaryPath, serviceName, githubRepo, artifactName string) error {
	if s.inputValidator == nil {
		return nil
	}
	if err := s.inputValidator(NormalizeProvider(provider), binaryPath, serviceName, githubRepo, artifactName); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAppInput, err)
	}
	return nil
}

func (s *AppStore) DB() *sql.DB {
	return s.db
}

// loadSecretHashCache returns the cached hash→app snapshot, building it from
// the database on a cache miss. The returned map must be treated as read-only.
func (s *AppStore) loadSecretHashCache() (map[string]App, error) {
	if m := s.secretHashCache.Load(); m != nil {
		return *m, nil
	}
	s.secretHashCacheMu.Lock()
	defer s.secretHashCacheMu.Unlock()
	if m := s.secretHashCache.Load(); m != nil {
		return *m, nil
	}
	rows, err := s.db.Query(
		`SELECT id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, enabled, created_at, updated_at, run_as_user, hardening, health_url, require_digest, provider,
		        startup_timeout_sec, soak_sec, staging_app_id, require_staging_pass
		 FROM apps WHERE enabled = 1`,
	)
	if err != nil {
		return nil, fmt.Errorf("app_store: load secret hash cache: %w", err)
	}
	defer rows.Close()

	m := make(map[string]App)
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		m[app.WebhookSecretHash] = app
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("app_store: load secret hash cache: %w", err)
	}
	if s.testHookAfterQuery != nil {
		s.testHookAfterQuery()
	}
	s.secretHashCache.Store(&m)
	return m, nil
}

// invalidateSecretHashCache drops the cached snapshot so the next
// GetBySecretHash rebuilds it. Call after any write that adds, removes,
// re-enables/disables, or re-secrets an app.
func (s *AppStore) invalidateSecretHashCache() {
	s.secretHashCacheMu.Lock()
	s.secretHashCache.Store(nil)
	s.secretHashCacheMu.Unlock()
}

func NewAppStore(db *sql.DB) (*AppStore, error) {
	schema := `CREATE TABLE IF NOT EXISTS apps (
		id                  TEXT PRIMARY KEY,
		name                TEXT NOT NULL,
		webhook_secret_hash TEXT NOT NULL UNIQUE,
		binary_path         TEXT NOT NULL UNIQUE,
		service_name        TEXT NOT NULL UNIQUE,
		github_repo         TEXT NOT NULL,
		artifact_name       TEXT NOT NULL,
		enabled             INTEGER NOT NULL DEFAULT 1,
		created_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at          DATETIME DEFAULT CURRENT_TIMESTAMP
	)`
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("app_store: create table: %w", err)
	}
	// The per-app settings columns are added by migration v1 too (same definitions);
	// adding them here keeps the store usable before Migrate has run. Idempotent.
	if err := ensureAppSettingsColumns(db); err != nil {
		return nil, fmt.Errorf("app_store: %w", err)
	}
	return &AppStore{db: db}, nil
}

func ensureAppSettingsColumns(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, col := range v1Columns {
		switch col.column {
		case "run_as_user", "hardening", "health_url", "require_digest":
		default:
			continue
		}
		if err := addColumnIfMissing(tx, col.table, col.column, col.definition); err != nil {
			return err
		}
	}
	// apps.provider (migration v2): every query of this store names it.
	for _, col := range v2Columns {
		if col.table != "apps" {
			continue
		}
		if err := addColumnIfMissing(tx, col.table, col.column, col.definition); err != nil {
			return err
		}
	}
	// The phase-3 policy columns (migration v5, same definitions).
	for _, col := range v5Columns {
		if err := addColumnIfMissing(tx, col.table, col.column, col.definition); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GenerateWebhookSecret returns a fresh webhook secret: 32 random bytes, base64url
// without padding (43 characters, ~256 bits). Used when the admin does not supply one
// and when a secret is rotated (FR-055).
func GenerateWebhookSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("app_store: generate webhook secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func HashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func generateID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("app_store: generate id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// Create inserts a GitHub app (provider "github"); use CreateWithConfig to choose
// another provider.
func (s *AppStore) Create(name, secret, binaryPath, serviceName, githubRepo, artifactName string) (*App, error) {
	if err := s.checkInput(ProviderGitHub, binaryPath, serviceName, githubRepo, artifactName); err != nil {
		return nil, err
	}
	id, err := generateID()
	if err != nil {
		return nil, err
	}

	hash := HashSecret(secret)

	_, err = s.db.Exec(
		`INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, provider)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, name, hash, binaryPath, serviceName, githubRepo, artifactName, ProviderGitHub,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrDuplicateApp
		}
		return nil, fmt.Errorf("app_store: insert: %w", err)
	}

	s.invalidateSecretHashCache()
	return s.Get(id)
}

// CreateAppInput is everything one app needs at creation (FR-028).
type CreateAppInput struct {
	Name, Secret                                      string
	BinaryPath, ServiceName, GithubRepo, ArtifactName string
	// Provider is the release provider; "" = ProviderGitHub.
	Provider string
	EnvVars  []EnvVar
	Args     []string
	// Settings is written with the row; nil keeps the column defaults.
	Settings *AppSettings
	// Policy is the phase-3 deploy policy written with the row; nil keeps the defaults.
	Policy *AppPolicy
}

// AppPolicy is the phase-3 deploy policy stored beside the app settings (data-model
// §1.10). It is a separate unit from AppSettings so that code that only knows the
// older settings can never reset it by writing a zero value.
type AppPolicy struct {
	StartupTimeoutSec  int
	SoakSec            int
	StagingAppID       string
	RequireStagingPass bool
}

// Bounds of AppPolicy (data-model §1.10).
const (
	MinStartupTimeoutSec = 5
	MaxStartupTimeoutSec = 300
	MaxSoakSec           = 600
)

// ErrInvalidAppPolicy is wrapped by every ValidatePolicy failure.
var ErrInvalidAppPolicy = errors.New("app policy invalid")

// ValidatePolicy checks the ranges and the pairing that need no other app: startup
// timeout 5..300, soak 0..600, requireStagingPass needs a staging app id. Whether the
// staging app exists and is not chained is checked where the apps are known.
func (p AppPolicy) ValidatePolicy() error {
	if p.StartupTimeoutSec < MinStartupTimeoutSec || p.StartupTimeoutSec > MaxStartupTimeoutSec {
		return fmt.Errorf("%w: startupTimeoutSec must be %d..%d", ErrInvalidAppPolicy, MinStartupTimeoutSec, MaxStartupTimeoutSec)
	}
	if p.SoakSec < 0 || p.SoakSec > MaxSoakSec {
		return fmt.Errorf("%w: soakSec must be 0..%d", ErrInvalidAppPolicy, MaxSoakSec)
	}
	if p.RequireStagingPass && p.StagingAppID == "" {
		return fmt.Errorf("%w: requireStagingPass needs stagingAppId", ErrInvalidAppPolicy)
	}
	return nil
}

// CheckStagingPair checks the staging app of appID (appID is "" for an app being created):
// it is another app that exists and has no staging app of its own, and an app that is the
// staging app of another one has none either (no chain, no loop; data-model §1.10, FR-057).
// An empty stagingID (no staging app) is always valid. Every failure wraps ErrInvalidAppPolicy.
func (s *AppStore) CheckStagingPair(appID, stagingID string) error {
	if stagingID == "" {
		return nil
	}
	if stagingID == appID {
		return fmt.Errorf("%w: stagingAppId cannot be the app itself", ErrInvalidAppPolicy)
	}
	var theirs string
	switch err := s.db.QueryRow(`SELECT staging_app_id FROM apps WHERE id = ?`, stagingID).Scan(&theirs); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: stagingAppId names no app", ErrInvalidAppPolicy)
	case err != nil:
		return fmt.Errorf("app_store: staging app: %w", err)
	}
	if theirs != "" {
		return fmt.Errorf("%w: the staging app has a staging app itself", ErrInvalidAppPolicy)
	}
	if appID != "" {
		var staged int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM apps WHERE staging_app_id = ?`, appID).Scan(&staged); err != nil {
			return fmt.Errorf("app_store: staging pair: %w", err)
		}
		if staged > 0 {
			return fmt.Errorf("%w: the app is the staging app of another app", ErrInvalidAppPolicy)
		}
	}
	return nil
}

// UpdatePolicy replaces the phase-3 deploy policy of one app. An app cannot be its
// own staging app; the staging app must pass CheckStagingPair.
func (s *AppStore) UpdatePolicy(id string, p AppPolicy) error {
	if err := p.ValidatePolicy(); err != nil {
		return err
	}
	if err := s.CheckStagingPair(id, p.StagingAppID); err != nil {
		return err
	}
	result, err := s.db.Exec(
		`UPDATE apps SET startup_timeout_sec = ?, soak_sec = ?, staging_app_id = ?, require_staging_pass = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		p.StartupTimeoutSec, p.SoakSec, p.StagingAppID, boolToInt(p.RequireStagingPass), id,
	)
	if err != nil {
		return fmt.Errorf("app_store: update policy: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app_store: update policy rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}
	s.invalidateSecretHashCache()
	return nil
}

// AppSettings are the per-app deploy settings stored beside the core app fields.
type AppSettings struct {
	RunAsUser     string
	Hardening     bool
	HealthURL     string
	RequireDigest bool
}

// UpdateSettings replaces the per-app deploy settings (FR-042, FR-045, FR-047).
func (s *AppStore) UpdateSettings(id string, set AppSettings) error {
	result, err := s.db.Exec(
		`UPDATE apps SET run_as_user = ?, hardening = ?, health_url = ?, require_digest = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		set.RunAsUser, boolToInt(set.Hardening), set.HealthURL, boolToInt(set.RequireDigest), id,
	)
	if err != nil {
		return fmt.Errorf("app_store: update settings: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app_store: update settings rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}
	s.invalidateSecretHashCache()
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CreateWithConfig creates the app together with its environment variables and
// arguments in ONE transaction (B55, FR-028): either every row exists afterwards or
// none does. Env names and arguments are validated before anything is written
// (ErrInvalidAppConfig). A duplicate binary path, service name or secret is
// ErrDuplicateApp.
func (s *AppStore) CreateWithConfig(in CreateAppInput) (*App, error) {
	provider := NormalizeProvider(in.Provider)
	if err := s.checkInput(provider, in.BinaryPath, in.ServiceName, in.GithubRepo, in.ArtifactName); err != nil {
		return nil, err
	}
	for _, v := range in.EnvVars {
		if err := ValidateEnvVarName(v.Name); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidAppConfig, err)
		}
	}
	if len(in.Args) > maxServiceArgs {
		return nil, fmt.Errorf("%w: too many arguments: %d, max %d", ErrInvalidAppConfig, len(in.Args), maxServiceArgs)
	}
	for _, a := range in.Args {
		if err := ValidateServiceArg(a); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidAppConfig, err)
		}
	}
	envJSON, err := json.Marshal(in.EnvVars)
	if err != nil {
		return nil, fmt.Errorf("app_store: encode env: %w", err)
	}
	argsJSON, err := json.Marshal(in.Args)
	if err != nil {
		return nil, fmt.Errorf("app_store: encode args: %w", err)
	}
	id, err := generateID()
	if err != nil {
		return nil, err
	}

	if in.Policy != nil {
		if err := in.Policy.ValidatePolicy(); err != nil {
			return nil, err
		}
		if err := s.CheckStagingPair("", in.Policy.StagingAppID); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("app_store: begin create: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	if _, err := tx.Exec(
		`INSERT INTO apps (id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, provider)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, in.Name, HashSecret(in.Secret), in.BinaryPath, in.ServiceName, in.GithubRepo, in.ArtifactName, provider,
	); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrDuplicateApp
		}
		return nil, fmt.Errorf("app_store: insert: %w", err)
	}
	if in.Settings != nil {
		if _, err := tx.Exec(
			`UPDATE apps SET run_as_user = ?, hardening = ?, health_url = ?, require_digest = ? WHERE id = ?`,
			in.Settings.RunAsUser, boolToInt(in.Settings.Hardening), in.Settings.HealthURL, boolToInt(in.Settings.RequireDigest), id,
		); err != nil {
			return nil, fmt.Errorf("app_store: insert settings: %w", err)
		}
	}
	if in.Policy != nil {
		if in.Policy.StagingAppID == id {
			return nil, fmt.Errorf("%w: stagingAppId cannot be the app itself", ErrInvalidAppPolicy)
		}
		if _, err := tx.Exec(
			`UPDATE apps SET startup_timeout_sec = ?, soak_sec = ?, staging_app_id = ?, require_staging_pass = ? WHERE id = ?`,
			in.Policy.StartupTimeoutSec, in.Policy.SoakSec, in.Policy.StagingAppID, boolToInt(in.Policy.RequireStagingPass), id,
		); err != nil {
			return nil, fmt.Errorf("app_store: insert policy: %w", err)
		}
	}
	if len(in.EnvVars) > 0 {
		if _, err := tx.Exec(appEnvDDL); err != nil {
			return nil, fmt.Errorf("app_store: create app_env table: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO app_env (app_id, vars, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, id, string(envJSON)); err != nil {
			return nil, fmt.Errorf("app_store: insert env: %w", err)
		}
	}
	if len(in.Args) > 0 {
		if _, err := tx.Exec(appArgsDDL); err != nil {
			return nil, fmt.Errorf("app_store: create app_args table: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO app_args (app_id, args, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, id, string(argsJSON)); err != nil {
			return nil, fmt.Errorf("app_store: insert args: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("app_store: commit create: %w", err)
	}
	s.invalidateSecretHashCache()
	return s.Get(id)
}

func (s *AppStore) List() ([]App, error) {
	rows, err := s.db.Query(
		`SELECT id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, enabled, created_at, updated_at, run_as_user, hardening, health_url, require_digest, provider,
		        startup_timeout_sec, soak_sec, staging_app_id, require_staging_pass
		 FROM apps ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("app_store: list: %w", err)
	}
	defer rows.Close()

	var apps []App
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

func (s *AppStore) Get(id string) (*App, error) {
	row := s.db.QueryRow(
		`SELECT id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, enabled, created_at, updated_at, run_as_user, hardening, health_url, require_digest, provider,
		        startup_timeout_sec, soak_sec, staging_app_id, require_staging_pass
		 FROM apps WHERE id = ?`,
		id,
	)
	app, err := scanAppRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("app_store: app %q not found", id)
		}
		return nil, fmt.Errorf("app_store: get: %w", err)
	}
	return &app, nil
}

// GetBySecretHash returns the enabled app whose webhook secret hashes to hash,
// or (nil, nil) if none matches. It is served from an in-memory snapshot
// (see secretHashCache); the database is touched only to (re)build the snapshot
// after a write invalidates it.
func (s *AppStore) GetBySecretHash(hash string) (*App, error) {
	m, err := s.loadSecretHashCache()
	if err != nil {
		return nil, err
	}
	// Map indexing copies the value, so &app never aliases the shared snapshot.
	app, ok := m[hash]
	if !ok {
		return nil, nil
	}
	return &app, nil
}

// Update changes the core fields of an app and keeps its stored provider.
func (s *AppStore) Update(id, name, binaryPath, serviceName, githubRepo, artifactName string, enabled bool) error {
	return s.UpdateWithOptionalSecret(id, name, "", binaryPath, serviceName, githubRepo, artifactName, enabled)
}

// UpdateWithOptionalSecret is Update that also replaces the webhook secret when
// secret is non-empty. The stored provider is kept (and used to validate the repo
// path); UpdateApp changes the provider too.
func (s *AppStore) UpdateWithOptionalSecret(id, name, secret, binaryPath, serviceName, githubRepo, artifactName string, enabled bool) error {
	provider := ProviderGitHub
	if s.inputValidator != nil {
		var stored string
		err := s.db.QueryRow(`SELECT provider FROM apps WHERE id = ?`, id).Scan(&stored)
		switch {
		case err == nil:
			provider = NormalizeProvider(stored)
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("app_store: app %q not found", id)
		default:
			return fmt.Errorf("app_store: read provider: %w", err)
		}
	}
	return s.update(id, AppUpdate{Name: name, Secret: secret, BinaryPath: binaryPath, ServiceName: serviceName, GithubRepo: githubRepo, ArtifactName: artifactName, Enabled: enabled}, provider, false)
}

// AppUpdate is the full set of core fields UpdateApp writes.
type AppUpdate struct {
	Name string
	// Secret replaces the webhook secret when non-empty.
	Secret                                            string
	BinaryPath, ServiceName, GithubRepo, ArtifactName string
	// Provider is written as given; "" = ProviderGitHub.
	Provider string
	Enabled  bool
}

// UpdateApp changes the core fields of an app including its release provider.
func (s *AppStore) UpdateApp(id string, u AppUpdate) error {
	return s.update(id, u, NormalizeProvider(u.Provider), true)
}

func (s *AppStore) update(id string, u AppUpdate, provider string, writeProvider bool) error {
	if err := s.checkInput(provider, u.BinaryPath, u.ServiceName, u.GithubRepo, u.ArtifactName); err != nil {
		return err
	}
	set := `name = ?, binary_path = ?, service_name = ?, github_repo = ?, artifact_name = ?, enabled = ?`
	args := []any{u.Name, u.BinaryPath, u.ServiceName, u.GithubRepo, u.ArtifactName, boolToInt(u.Enabled)}
	if u.Secret != "" {
		set += `, webhook_secret_hash = ?`
		args = append(args, HashSecret(u.Secret))
	}
	if writeProvider {
		set += `, provider = ?`
		args = append(args, provider)
	}
	args = append(args, id)
	result, err := s.db.Exec(`UPDATE apps SET `+set+`, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, args...)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicateApp
		}
		return fmt.Errorf("app_store: update with optional secret: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app_store: update with optional secret rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}
	s.invalidateSecretHashCache()
	return nil
}

func (s *AppStore) RotateSecret(id, newSecret string) error {
	hash := HashSecret(newSecret)

	result, err := s.db.Exec(
		`UPDATE apps SET webhook_secret_hash = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		hash, id,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrDuplicateApp
		}
		return fmt.Errorf("app_store: rotate secret: %w", err)
	}

	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app_store: rotate secret rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}
	s.invalidateSecretHashCache()
	return nil
}

func (s *AppStore) SetEnabled(id string, enabled bool) error {
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}

	result, err := s.db.Exec(
		`UPDATE apps SET enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		enabledInt, id,
	)
	if err != nil {
		return fmt.Errorf("app_store: set enabled: %w", err)
	}

	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("app_store: set enabled rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}
	s.invalidateSecretHashCache()
	return nil
}

func (s *AppStore) BootstrapIfEmpty(legacy *config.LegacyBootstrapConfig) (*App, error) {
	if legacy == nil {
		return nil, nil
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM apps`).Scan(&count); err != nil {
		return nil, fmt.Errorf("app_store: bootstrap count: %w", err)
	}
	if count > 0 {
		row := s.db.QueryRow(
			`SELECT id, name, webhook_secret_hash, binary_path, service_name, github_repo, artifact_name, enabled, created_at, updated_at, run_as_user, hardening, health_url, require_digest, provider,
		        startup_timeout_sec, soak_sec, staging_app_id, require_staging_pass
			 FROM apps ORDER BY created_at ASC LIMIT 1`,
		)
		app, err := scanAppRow(row)
		if err != nil {
			return nil, fmt.Errorf("app_store: bootstrap get existing: %w", err)
		}
		return &app, nil
	}

	return s.Create("default", legacy.Secret, legacy.BinaryPath, legacy.ServiceName, legacy.GithubRepo, legacy.ArtifactName)
}

func (s *AppStore) Delete(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("app_store: begin tx: %w", err)
	}
	defer tx.Rollback()

	var activeCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM deploy_jobs WHERE app_id = ? AND status IN ('in_progress', 'cancel_requested')`, id).Scan(&activeCount); err != nil {
		return fmt.Errorf("app_store: check active deploys: %w", err)
	}
	if activeCount > 0 {
		return ErrActiveDeployExists
	}

	// B14/FR-035: everything that belongs to the app goes in the SAME transaction —
	// its env vars (secrets) and args as much as its jobs — so a failure in any child
	// delete leaves the app and all its data intact. The tables belong to other stores
	// that may not have been constructed on this database, hence the existence check
	// (the names are constants, never request data).
	for _, table := range []string{"app_env", "app_args"} {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&exists); err != nil {
			return fmt.Errorf("app_store: check %s table: %w", table, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE app_id = ?`, id); err != nil {
			return fmt.Errorf("app_store: delete %s: %w", table, err)
		}
	}

	if _, err := tx.Exec(`DELETE FROM deploy_jobs WHERE app_id = ?`, id); err != nil {
		return fmt.Errorf("app_store: delete jobs: %w", err)
	}

	result, err := tx.Exec(`DELETE FROM apps WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("app_store: delete app: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("app_store: app %q not found", id)
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.invalidateSecretHashCache()
	if s.onJobsDeleted != nil {
		s.onJobsDeleted()
	}
	return nil
}

func (s *AppStore) ListWithLastDeploy() ([]AppWithLastDeploy, error) {
	rows, err := s.db.Query(`
		SELECT a.id, a.name, a.webhook_secret_hash, a.binary_path, a.service_name,
		       a.github_repo, a.artifact_name, a.enabled, a.created_at, a.updated_at,
		       a.run_as_user, a.hardening, a.health_url, a.require_digest, a.provider,
		       a.startup_timeout_sec, a.soak_sec, a.staging_app_id, a.require_staging_pass,
		       j.id, j.tag, j.status, j.download_bytes, j.download_speed_bps, j.created_at
		FROM apps a
		LEFT JOIN (
		  SELECT id, app_id, tag, status, download_bytes, download_speed_bps, created_at,
		         ROW_NUMBER() OVER (PARTITION BY app_id ORDER BY seq DESC) as rn
		  FROM deploy_jobs
		) j ON j.app_id = a.id AND j.rn = 1
		ORDER BY a.created_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("app_store: list with last deploy: %w", err)
	}
	defer rows.Close()

	var apps []AppWithLastDeploy
	for rows.Next() {
		var a AppWithLastDeploy
		var enabled, hardening, requireDigest, requireStagingPass int
		var jobID, tag, status sql.NullString
		var downloadBytes sql.NullInt64
		var downloadSpeed sql.NullFloat64
		var deployedAt sql.NullTime
		if err := rows.Scan(
			&a.ID, &a.Name, &a.WebhookSecretHash, &a.BinaryPath,
			&a.ServiceName, &a.GithubRepo, &a.ArtifactName,
			&enabled, &a.CreatedAt, &a.UpdatedAt,
			&a.RunAsUser, &hardening, &a.HealthURL, &requireDigest, &a.Provider,
			&a.StartupTimeoutSec, &a.SoakSec, &a.StagingAppID, &requireStagingPass,
			&jobID, &tag, &status, &downloadBytes, &downloadSpeed, &deployedAt,
		); err != nil {
			return nil, fmt.Errorf("app_store: scan with last deploy: %w", err)
		}
		a.Enabled = enabled == 1
		a.Hardening = hardening == 1
		a.RequireDigest = requireDigest == 1
		a.RequireStagingPass = requireStagingPass == 1
		if jobID.Valid {
			a.LastJobID = jobID.String
		}
		if tag.Valid {
			a.LastDeployTag = tag.String
		}
		if status.Valid {
			a.LastDeployStatus = status.String
			a.LastJobStatus = status.String
		}
		if downloadBytes.Valid {
			a.LastDownloadBytes = downloadBytes.Int64
		}
		if downloadSpeed.Valid {
			a.LastDownloadSpeedBPS = downloadSpeed.Float64
		}
		if deployedAt.Valid {
			t := deployedAt.Time
			a.LastDeployTime = &t
		}
		apps = append(apps, a)
	}
	return apps, rows.Err()
}

func isUniqueViolation(err error) bool {
	sqliteErr, ok := errors.AsType[*sqlite.Error](err)
	return ok && sqliteErr.Code() == sqliteConstraintUnique
}

func scanApp(rows *sql.Rows) (App, error) {
	var app App
	var enabled, hardening, requireDigest, requireStagingPass int
	if err := rows.Scan(
		&app.ID, &app.Name, &app.WebhookSecretHash, &app.BinaryPath,
		&app.ServiceName, &app.GithubRepo, &app.ArtifactName,
		&enabled, &app.CreatedAt, &app.UpdatedAt,
		&app.RunAsUser, &hardening, &app.HealthURL, &requireDigest, &app.Provider,
		&app.StartupTimeoutSec, &app.SoakSec, &app.StagingAppID, &requireStagingPass,
	); err != nil {
		return App{}, fmt.Errorf("app_store: scan: %w", err)
	}
	app.Enabled = enabled == 1
	app.Hardening = hardening == 1
	app.RequireDigest = requireDigest == 1
	app.RequireStagingPass = requireStagingPass == 1
	return app, nil
}

func scanAppRow(row *sql.Row) (App, error) {
	var app App
	var enabled, hardening, requireDigest, requireStagingPass int
	if err := row.Scan(
		&app.ID, &app.Name, &app.WebhookSecretHash, &app.BinaryPath,
		&app.ServiceName, &app.GithubRepo, &app.ArtifactName,
		&enabled, &app.CreatedAt, &app.UpdatedAt,
		&app.RunAsUser, &hardening, &app.HealthURL, &requireDigest, &app.Provider,
		&app.StartupTimeoutSec, &app.SoakSec, &app.StagingAppID, &requireStagingPass,
	); err != nil {
		return App{}, err
	}
	app.Enabled = enabled == 1
	app.Hardening = hardening == 1
	app.RequireDigest = requireDigest == 1
	app.RequireStagingPass = requireStagingPass == 1
	return app, nil
}
