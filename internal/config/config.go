package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ServiceConfig struct {
	ListenAddr  string
	QueueDBPath string
	QueueMax    int
	DownloadDNS string
	// CookieSecure sets the Secure flag (and the __Host- name prefix) on the admin session cookie. Default true (FR-010); plain-HTTP installations must set COOKIE_SECURE=false explicitly.
	CookieSecure bool
	// GitHubToken authenticates GitHub Releases API calls. Optional; empty means unauthenticated requests (subject to GitHub's lower rate limit).
	GitHubToken string
	// GitLabToken (GITLAB_TOKEN) authenticates GitLab Releases API calls and asset
	// downloads (PRIVATE-TOKEN, read_api scope) for apps whose provider is gitlab.
	// Optional: public projects need none. A token saved in the admin UI wins.
	GitLabToken string
	// GitLabBaseURL (GITLAB_BASE_URL) is the GitLab instance, https://gitlab.com by
	// default; set it for a self-managed GitLab. A base URL saved in the admin UI wins.
	GitLabBaseURL string
	// SelfServiceName is the systemd unit name of auto-deploy itself, used by the
	// admin "Application Logs" view to read this service's own journal for
	// diagnosis. Override via SELF_SERVICE_NAME when the unit is named differently.
	SelfServiceName string
	// SessionKeyPath is where the persistent session signing key lives (Q-1).
	// Default: session.key next to the queue database. Override via SESSION_KEY_PATH.
	SessionKeyPath string
	// TrustedProxyCIDRs lists the proxy address ranges whose CF-Connecting-IP /
	// X-Forwarded-For / X-Forwarded-Proto headers are believed (Q-5). Default empty:
	// forwarding headers are ignored and the socket address is the client IP.
	TrustedProxyCIDRs []*net.IPNet
	// ServiceWatchInterval is the round interval of the shared systemd watcher of the
	// realtime service topic (specs/002 Q-3=A): SERVICE_WATCH_INTERVAL, a Go duration
	// ("5s") or whole seconds ("5"); default 5 s, kept within 2 s..60 s.
	ServiceWatchInterval time.Duration
	// LegacyTokenCreate (LEGACY_TOKEN_CREATE, default true in this release): POST /tokens
	// without scopes still creates a legacy_full token (v1.18.0 behaviour, 003 HANDOFF
	// §6b.3). false: a new token must carry scopes (400 scopes_required).
	LegacyTokenCreate bool
	// AppEnvDir (APP_ENV_DIR, default /etc/auto-deploy/env, Q10): one 0600 env file per
	// generated unit; the unit points to it with EnvironmentFile= (003 FR-014).
	AppEnvDir string
	// AuditRetentionDays (AUDIT_RETENTION_DAYS, default 90, Q15): audit rows older than
	// this are deleted by the hourly sweeper (003 FR-020).
	AuditRetentionDays int
	// Job wait (003 FR-026, Q5, Q16): JOB_WAIT_MAX_HOLD (default 25 s, at most 40 s: under
	// the 45 s write timeout), JOB_WAIT_PER_CREDENTIAL (4), JOB_WAIT_GLOBAL (32).
	JobWaitMaxHold       time.Duration
	JobWaitPerCredential int
	JobWaitGlobal        int
	// ArtifactWait (ARTIFACT_WAIT_SEC, default 120, 0 = off, Q20): how long a webhook deploy
	// waits for a release asset that is still being uploaded (003 FR-067).
	ArtifactWait time.Duration
	// ReleaseCachePerApp (RELEASE_CACHE_PER_APP, default 3, 0 = off, R-H1): how many released
	// binaries per app are kept on disk for an offline rollback (003 FR-045, NFR-013).
	ReleaseCachePerApp int
}

// Bounds of SERVICE_WATCH_INTERVAL (data-model.md "ServiceWatcher").
const (
	DefaultServiceWatchInterval = 5 * time.Second
	MinServiceWatchInterval     = 2 * time.Second
	MaxServiceWatchInterval     = 60 * time.Second
)

type LegacyBootstrapConfig struct {
	Secret       string
	BinaryPath   string
	ServiceName  string
	GithubRepo   string
	ArtifactName string
}

// LoadServiceConfig reads the service configuration; any invalid value is an error.
func LoadServiceConfig() (*ServiceConfig, error) {
	return loadServiceConfig(false)
}

// LoadServiceConfigForStart is LoadServiceConfig for the server start (T089 CR-9): an
// invalid SERVICE_WATCH_INTERVAL is logged and replaced by the default (5 s) instead of
// failing the start, so a typo in the env of a self-deploy cannot stop the new binary. A value
// outside 2 s..60 s is still clamped; every other setting is as strict as LoadServiceConfig.
func LoadServiceConfigForStart() (*ServiceConfig, error) {
	return loadServiceConfig(true)
}

func loadServiceConfig(lenientWatch bool) (*ServiceConfig, error) {
	queueMax, queueDBPath, err := parseQueueConfig(
		envOrDefault("DEPLOY_QUEUE_MAX", "10"),
		envOrDefault("DEPLOY_QUEUE_DB_PATH", "deploy-queue.db"),
	)
	if err != nil {
		return nil, err
	}

	trusted, err := ParseCIDRList(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if err != nil {
		return nil, err
	}

	cookieSecure, err := parseBoolEnv("COOKIE_SECURE", true)
	if err != nil {
		return nil, err
	}

	legacyTokenCreate, err := parseBoolEnv("LEGACY_TOKEN_CREATE", true)
	if err != nil {
		return nil, err
	}

	retention, err := strconv.Atoi(envOrDefault("AUDIT_RETENTION_DAYS", "90"))
	if err != nil || retention < 1 {
		return nil, fmt.Errorf("AUDIT_RETENTION_DAYS must be a positive number of days, got %q", os.Getenv("AUDIT_RETENTION_DAYS"))
	}

	waitHold, err := time.ParseDuration(envOrDefault("JOB_WAIT_MAX_HOLD", "25s"))
	if err != nil || waitHold <= 0 {
		return nil, fmt.Errorf("JOB_WAIT_MAX_HOLD must be a positive duration such as 25s, got %q", os.Getenv("JOB_WAIT_MAX_HOLD"))
	}
	if waitHold > 40*time.Second {
		waitHold = 40 * time.Second // the server's write timeout is 45 s
	}
	waitPerCred, err := strconv.Atoi(envOrDefault("JOB_WAIT_PER_CREDENTIAL", "4"))
	if err != nil || waitPerCred < 1 {
		return nil, fmt.Errorf("JOB_WAIT_PER_CREDENTIAL must be a positive number, got %q", os.Getenv("JOB_WAIT_PER_CREDENTIAL"))
	}
	waitGlobal, err := strconv.Atoi(envOrDefault("JOB_WAIT_GLOBAL", "32"))
	if err != nil || waitGlobal < 1 {
		return nil, fmt.Errorf("JOB_WAIT_GLOBAL must be a positive number, got %q", os.Getenv("JOB_WAIT_GLOBAL"))
	}

	artifactWaitSec, err := strconv.Atoi(envOrDefault("ARTIFACT_WAIT_SEC", "120"))
	if err != nil || artifactWaitSec < 0 {
		return nil, fmt.Errorf("ARTIFACT_WAIT_SEC must be a number of seconds (0 = off), got %q", os.Getenv("ARTIFACT_WAIT_SEC"))
	}

	cachePerApp, err := strconv.Atoi(envOrDefault("RELEASE_CACHE_PER_APP", "3"))
	if err != nil || cachePerApp < 0 {
		return nil, fmt.Errorf("RELEASE_CACHE_PER_APP must be a number of releases per app (0 = off), got %q", os.Getenv("RELEASE_CACHE_PER_APP"))
	}

	appEnvDir := envOrDefault("APP_ENV_DIR", "/etc/auto-deploy/env")
	if !filepath.IsAbs(appEnvDir) {
		return nil, fmt.Errorf("APP_ENV_DIR must be an absolute path, got %q", appEnvDir)
	}

	watchInterval, err := ParseServiceWatchInterval(os.Getenv("SERVICE_WATCH_INTERVAL"))
	if err != nil {
		if !lenientWatch {
			return nil, err
		}
		slog.Warn("config: invalid SERVICE_WATCH_INTERVAL ignored; using the default", "err", err, "default", DefaultServiceWatchInterval)
		watchInterval = DefaultServiceWatchInterval
	}

	return &ServiceConfig{
		ListenAddr:        envOrDefault("LISTEN_ADDR", ":9000"),
		QueueDBPath:       queueDBPath,
		QueueMax:          queueMax,
		DownloadDNS:       envOrDefault("DOWNLOAD_DNS", "1.1.1.1"),
		CookieSecure:      cookieSecure,
		GitHubToken:       envOrDefault("GITHUB_TOKEN", ""),
		GitLabToken:       envOrDefault("GITLAB_TOKEN", ""),
		GitLabBaseURL:     envOrDefault("GITLAB_BASE_URL", "https://gitlab.com"),
		SelfServiceName:   envOrDefault("SELF_SERVICE_NAME", "auto-deploy.service"),
		SessionKeyPath:    envOrDefault("SESSION_KEY_PATH", filepath.Join(filepath.Dir(queueDBPath), "session.key")),
		TrustedProxyCIDRs: trusted,

		ServiceWatchInterval: watchInterval,
		LegacyTokenCreate:    legacyTokenCreate,
		AppEnvDir:            filepath.Clean(appEnvDir),
		AuditRetentionDays:   retention,
		JobWaitMaxHold:       waitHold,
		JobWaitPerCredential: waitPerCred,
		JobWaitGlobal:        waitGlobal,
		ArtifactWait:         time.Duration(artifactWaitSec) * time.Second,
		ReleaseCachePerApp:   cachePerApp,
	}, nil
}

// ParseServiceWatchInterval reads SERVICE_WATCH_INTERVAL: empty is the default, a Go
// duration ("5s", "1m") or whole seconds ("5"); a value outside 2 s..60 s is clamped.
func ParseServiceWatchInterval(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultServiceWatchInterval, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		n, nerr := strconv.Atoi(v)
		if nerr != nil {
			return 0, fmt.Errorf("SERVICE_WATCH_INTERVAL must be a duration such as 5s or a number of seconds, got %q", v)
		}
		d = time.Duration(n) * time.Second
	}
	switch {
	case d < MinServiceWatchInterval:
		d = MinServiceWatchInterval
	case d > MaxServiceWatchInterval:
		d = MaxServiceWatchInterval
	}
	return d, nil
}

// ParseCIDRList parses a comma-separated list of CIDRs or bare IPs (the value of
// TRUSTED_PROXY_CIDRS). An empty string is an empty list; a bad entry is an error
// that names the variable.
func ParseCIDRList(list string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "/") {
			ip := net.ParseIP(entry)
			if ip == nil {
				return nil, fmt.Errorf("TRUSTED_PROXY_CIDRS: invalid entry %q (want a CIDR such as 10.0.0.0/8 or an IP address)", entry)
			}
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, n, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, fmt.Errorf("TRUSTED_PROXY_CIDRS: invalid entry %q (want a CIDR such as 10.0.0.0/8 or an IP address)", entry)
		}
		out = append(out, n)
	}
	return out, nil
}

func LoadLegacyBootstrapConfig() *LegacyBootstrapConfig {
	secret, secretOK := os.LookupEnv("WEBHOOK_SECRET")
	binaryPath, binaryOK := os.LookupEnv("DEPLOY_BINARY_PATH")
	serviceName, serviceOK := os.LookupEnv("DEPLOY_SERVICE_NAME")
	githubRepo, repoOK := os.LookupEnv("GITHUB_REPO")
	artifactName, artifactOK := os.LookupEnv("ARTIFACT_NAME")

	if (!secretOK || secret == "") && (!binaryOK || binaryPath == "") && (!serviceOK || serviceName == "") && (!repoOK || githubRepo == "") && (!artifactOK || artifactName == "") {
		return nil
	}

	return &LegacyBootstrapConfig{
		Secret:       secret,
		BinaryPath:   binaryPath,
		ServiceName:  serviceName,
		GithubRepo:   githubRepo,
		ArtifactName: artifactName,
	}
}

// parseQueueConfig parses queue-related env vars and returns (queueMax, dbPath, error).
// Extracted for testability — config loading returns errors instead of exiting.
func parseQueueConfig(maxStr, dbPath string) (int, string, error) {
	n, err := strconv.Atoi(maxStr)
	if err != nil || n < 1 {
		return 0, "", fmt.Errorf("DEPLOY_QUEUE_MAX must be a positive integer, got %q", maxStr)
	}
	return n, dbPath, nil
}

// parseBoolEnv reads a boolean variable: unset or empty -> def; true/1/yes/on and
// false/0/no/off are accepted; anything else is a start error naming the variable
// (a typo must never silently weaken a security default).
func parseBoolEnv(key string, def bool) (bool, error) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "":
		return def, nil
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false, got %q", key, os.Getenv(key))
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
