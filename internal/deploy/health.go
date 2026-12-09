package deploy

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Health-check parameters (Q-13, FR-042): the unit must be "active" at three
// consecutive samples two seconds apart, its NRestarts must not rise, and the whole
// check is bounded to 30 s. The sleeps go through deployHealthCheckSleep, and the
// elapsed time is the sum of the sleeps, so tests run on a virtual clock.
const (
	healthRequiredActive = 3
	healthInterval       = 2 * time.Second
	healthMaxWait        = 30 * time.Second
	healthHTTPTimeout    = 5 * time.Second
	maxHealthURLLen      = 2048
)

// healthHTTPGet returns the status code of a GET on url; a seam for tests.
var healthHTTPGet = func(target string) (int, error) {
	client := &http.Client{
		Timeout: healthHTTPTimeout,
		// A redirect is an answer, not a success: do not follow it anywhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(target)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// readNRestarts returns the unit's NRestarts counter. ok is false when systemd does
// not report it (older systemd, stub, error); the restart check is then skipped.
func readNRestarts(serviceName string) (n int, ok bool) {
	out, err := systemctlUnit("show", serviceName, "-p", "NRestarts", "--value")
	if err != nil {
		return 0, false
	}
	n, err = strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// soakInterval is the sampling interval of the soak window (003 J, FR-053).
const soakInterval = 10 * time.Second

// healthGate is one health check: the startup window (bounded by startup) and then the
// optional soak window. checkpoint is called before every sample (the cancel hook of the
// caller); soakCheckpoint is the same hook with the soak phase (nil = use checkpoint) and
// enterSoak is called once when the soak begins (the caller switches the phase to soak).
type healthGate struct {
	serviceName    string
	healthURL      string
	baseline       int
	haveBaseline   bool
	startup        time.Duration
	soak           time.Duration
	checkpoint     func() error
	soakCheckpoint func() error
	enterSoak      func()
}

// healthStartupOf is the startup window of an app: its startupTimeoutSec, or the 30 s
// default when it is not set (0).
func healthStartupOf(startupTimeoutSec int) time.Duration {
	if startupTimeoutSec <= 0 {
		return healthMaxWait
	}
	return time.Duration(startupTimeoutSec) * time.Second
}

// runHealthCheck is the check with the default 30 s window and no soak (the config apply
// and the callers that do not know the per-app policy).
func runHealthCheck(serviceName, healthURL string, baseline int, haveBaseline bool, checkpoint func() error) (unhealthy, abort error) {
	return runHealthGate(healthGate{
		serviceName: serviceName, healthURL: healthURL, baseline: baseline, haveBaseline: haveBaseline,
		startup: healthMaxWait, checkpoint: checkpoint,
	})
}

// runHealthGate waits for the freshly restarted service to prove itself. A non-nil abort
// is returned as is and no verdict is made. Otherwise unhealthy is nil for a healthy
// service and the reason for an unhealthy one (the caller rolls back).
func runHealthGate(g healthGate) (unhealthy, abort error) {
	var elapsed time.Duration
	consecutive := 0
	lastStatus := ""
	for consecutive < healthRequiredActive {
		if err := g.checkpoint(); err != nil {
			return nil, err
		}
		if elapsed >= g.startup {
			return WithFailureCode(FailHealthTimeout, fmt.Errorf("service was not stably active within %s (last state %q)", g.startup, lastStatus)), nil
		}
		deployHealthCheckSleep(healthInterval)
		elapsed += healthInterval

		out, err := systemctlUnit("is-active", g.serviceName)
		lastStatus = strings.TrimSpace(string(out))
		slog.Info("health check", "elapsed", elapsed, "status", lastStatus, "consecutive", consecutive)
		if err == nil && lastStatus == "active" {
			consecutive++
		} else {
			consecutive = 0
		}
		if g.haveBaseline {
			if n, ok := readNRestarts(g.serviceName); ok && n > g.baseline {
				return WithFailureCode(FailHealthCrashloop, fmt.Errorf("service restarted itself %d time(s) during the health check (restart loop)", n-g.baseline)), nil
			}
		}
	}

	if g.healthURL != "" {
		lastProblem := ""
		for ready := false; !ready; {
			code, err := healthHTTPGet(g.healthURL)
			switch {
			case err != nil:
				lastProblem = "request failed"
				slog.Info("health url check", "error", err)
			case code >= 200 && code < 300:
				ready = true
			default:
				lastProblem = "status " + strconv.Itoa(code)
			}
			if ready {
				break
			}
			if err := g.checkpoint(); err != nil {
				return nil, err
			}
			if elapsed >= g.startup {
				return WithFailureCode(FailHealthURLFailed, fmt.Errorf("health URL did not return 2xx within %s (%s)", g.startup, lastProblem)), nil
			}
			deployHealthCheckSleep(healthInterval)
			elapsed += healthInterval
		}
	}
	return g.soakWindow()
}

// soakWindow keeps watching a service that passed the startup check for g.soak (003 J,
// FR-053): every soakInterval the unit must be active and its NRestarts must not rise. A
// crash is health_crashloop and the caller rolls back; the soak never changes the verdict
// of a service that stays up. g.soak <= 0 is no soak.
func (g healthGate) soakWindow() (unhealthy, abort error) {
	if g.soak <= 0 {
		return nil, nil
	}
	if g.enterSoak != nil {
		g.enterSoak()
	}
	checkpoint := g.soakCheckpoint
	if checkpoint == nil {
		checkpoint = g.checkpoint
	}
	for soaked := time.Duration(0); soaked < g.soak; {
		if err := checkpoint(); err != nil {
			return nil, err
		}
		step := min(soakInterval, g.soak-soaked)
		deployHealthCheckSleep(step)
		soaked += step

		out, err := systemctlUnit("is-active", g.serviceName)
		state := strings.TrimSpace(string(out))
		slog.Info("soak check", "soaked", soaked, "of", g.soak, "status", state)
		if err != nil || state != "active" {
			return WithFailureCode(FailHealthCrashloop, fmt.Errorf("service was %q %s into the %s soak window (crash)", state, soaked, g.soak)), nil
		}
		if g.haveBaseline {
			if n, ok := readNRestarts(g.serviceName); ok && n > g.baseline {
				return WithFailureCode(FailHealthCrashloop, fmt.Errorf("service restarted itself %d time(s) %s into the %s soak window (crash loop)", n-g.baseline, soaked, g.soak)), nil
			}
		}
	}
	return nil, nil
}

// ValidateHealthURL accepts an empty value (no HTTP health check) or an absolute
// http/https URL without credentials (FR-042).
func ValidateHealthURL(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > maxHealthURLLen {
		return fmt.Errorf("must be at most %d characters", maxHealthURLLen)
	}
	for _, r := range raw {
		if r < 0x21 || r == 0x7f {
			return fmt.Errorf("must not contain spaces or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("must be a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("must start with http:// or https://")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("must include a host")
	}
	if u.User != nil {
		return fmt.Errorf("must not contain credentials")
	}
	return nil
}
