package ops

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"path"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Preflight answers whether a deploy of a tag would pass, without creating a job, downloading the
// file or changing anything (003 I, FR-047, FR-048). One lookup of the release serves the
// existence, asset, size and digest checks (NC-29); the ELF magic and architecture come from the
// first 64 bytes of the asset (R-I1).

// Sentinel errors a ReleaseAssets implementation returns so the preflight can tell the failures
// of the release lookup apart without knowing the GitHub client.
var (
	ErrReleaseNotFound = errors.New("release not found")
	ErrAssetNotFound   = errors.New("release asset not found")
	ErrGitHubAuth      = errors.New("github refused the credential")
	ErrGitLabAuth      = errors.New("gitlab refused the credential")
)

// AssetInfo describes one release asset: what a single release lookup says about it.
type AssetInfo struct {
	Size int64
	// SizeUnknown: the release does not say how large the asset is (a GitLab release link); the
	// size then comes from the ranged read of the asset's start.
	SizeUnknown bool
	Digest      string // "sha256:<hex>", "" when the release publishes none
	// DownloadURL and Headers are what reading the asset needs.
	DownloadURL string
	Headers     map[string]string
}

// ReleaseAssets looks the release of tag up ONCE and describes its asset.
type ReleaseAssets interface {
	AssetInfo(ctx context.Context, repo, tag, artifact string) (*AssetInfo, error)
}

// PrefixResult is the start of a remote file and, when known, its whole size.
type PrefixResult struct {
	Bytes []byte
	Size  int64
}

// PreflightQueue is the part of the deploy queue the preflight reads.
type PreflightQueue interface {
	PendingCount(appID string) (int, error)
	MaxPending() int
}

// PreflightConfig wires a Preflight. Args may be nil.
type PreflightConfig struct {
	Apps     *store.AppStore
	Queue    PreflightQueue
	Env      *store.AppEnvStore
	Args     *store.AppArgsStore
	Releases ReleaseAssets
	// GitLabReleases looks up the releases of apps whose provider is gitlab (PR #4); nil = the
	// preflight answers provider_unsupported for them (never GitHub in their place).
	GitLabReleases ReleaseAssets
	// Prefix reads the first n bytes of url.
	Prefix func(ctx context.Context, url string, headers map[string]string, n int) (*PrefixResult, error)
	// Inspect and LookupUser default to deploy.InspectUnit and user.Lookup.
	Inspect    func(store.App) deploy.UnitInspection
	LookupUser func(string) (*user.User, error)
}

// PreflightCheck is one line of the answer. Code and Hint are set on a failure, and Hint also on a
// pass that is worth a remark (a hand-written unit, a drifted env file, a release without digest).
type PreflightCheck struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
	Hint string `json:"hint,omitempty"`
}

// PreflightResult is OK when every emitted check is OK. A check whose input is unavailable
// because an earlier one failed is not emitted.
type PreflightResult struct {
	OK     bool             `json:"ok"`
	Checks []PreflightCheck `json:"checks"`
}

// Preflight runs the checks.
type Preflight struct{ cfg PreflightConfig }

// NewPreflight builds a Preflight.
func NewPreflight(cfg PreflightConfig) *Preflight {
	if cfg.Inspect == nil {
		cfg.Inspect = deploy.InspectUnit
	}
	if cfg.LookupUser == nil {
		cfg.LookupUser = user.Lookup
	}
	return &Preflight{cfg: cfg}
}

// Run checks a deploy of tag for appID. An empty or invalid tag is a *ValidationError and an
// unknown app ErrNotFound; neither reaches GitHub. Everything else is an answer, not an error.
func (p *Preflight) Run(ctx context.Context, appID, tag string) (*PreflightResult, error) {
	if strings.TrimSpace(tag) == "" {
		return nil, &ValidationError{Fields: []FieldError{{Field: "tag", Message: "tag is required"}}}
	}
	if err := store.ValidateTag(tag); err != nil {
		return nil, &ValidationError{Fields: []FieldError{{Field: "tag", Message: "tag is not a valid release tag"}}}
	}
	app, err := p.cfg.Apps.Get(appID)
	if err != nil || app == nil {
		return nil, ErrNotFound
	}

	res := &PreflightResult{OK: true}
	add := func(c PreflightCheck) {
		if !c.OK {
			res.OK = false
		}
		res.Checks = append(res.Checks, c)
	}
	pass := func(name string) { add(PreflightCheck{Name: name, OK: true}) }
	passWith := func(name, hint string) { add(PreflightCheck{Name: name, OK: true, Hint: hint}) }
	fail := func(name, code, hint string) { add(PreflightCheck{Name: name, Code: code, Hint: hint}) }

	if app.Enabled {
		pass("app_enabled")
	} else {
		fail("app_enabled", "app_disabled", "The app is disabled. Enable it before deploying.")
	}

	if n, err := p.cfg.Queue.PendingCount(appID); err != nil {
		fail("queue_capacity", "internal_error", "The deploy queue could not be read. Try again.")
	} else if n >= p.cfg.Queue.MaxPending() {
		fail("queue_capacity", "queue_full", fmt.Sprintf("The app already has %d pending deploys, the most it holds. Wait for one to finish.", n))
	} else {
		pass("queue_capacity")
	}

	withRuntime := *app
	if vars, err := p.cfg.Env.Get(appID); err == nil {
		withRuntime.EnvVars = vars
	}
	if p.cfg.Args != nil {
		if args, err := p.cfg.Args.Get(appID); err == nil {
			withRuntime.Args = args
		}
	}
	insp := p.cfg.Inspect(withRuntime)
	if insp.Present {
		pass("unit_present")
		if insp.Managed {
			pass("unit_managed")
		} else {
			passWith("unit_managed", "The unit file was not written by auto-deploy, so changes to variables, arguments or user are not applied to it.")
		}
	} else {
		fail("unit_present", "unit_missing", "The systemd unit of the app does not exist. Create or apply the unit first.")
	}

	p.checkRunAs(app, add, pass, fail)
	p.checkRelease(ctx, app, tag, add, pass, passWith, fail)

	if insp.Present {
		if insp.EnvFileDrift {
			passWith("env_drift", "The env file differs from the stored variables. Apply the unit so the deploy starts with the current variables.")
		} else {
			pass("env_drift")
		}
	}
	return res, nil
}

func (p *Preflight) checkRunAs(app *store.App, add func(PreflightCheck), pass func(string), fail func(string, string, string)) {
	const name = "run_as_user_exists"
	if app.RunAsUser == "" || app.RunAsUser == "root" {
		pass(name)
		return
	}
	if _, err := p.cfg.LookupUser(app.RunAsUser); err != nil {
		fail(name, "app_invalid", "The user the app runs as does not exist on this host.")
		return
	}
	if bin := path.Clean(app.BinaryPath); bin == "/root" || strings.HasPrefix(bin, "/root/") {
		fail(name, "app_invalid", "The binary is under /root, which a non-root user cannot read. Move it or run the app as root.")
		return
	}
	pass(name)
}

// releaseSource picks the release lookup of the app's provider (PR #4) and the name the hints use.
// nil = this server cannot look the provider's releases up: the preflight says so instead of
// asking GitHub in its place.
func (p *Preflight) releaseSource(app *store.App) (ReleaseAssets, string) {
	switch store.NormalizeProvider(app.Provider) {
	case store.ProviderGitHub:
		return p.cfg.Releases, "GitHub"
	case store.ProviderGitLab:
		return p.cfg.GitLabReleases, "GitLab"
	}
	return nil, ""
}

func (p *Preflight) checkRelease(ctx context.Context, app *store.App, tag string, add func(PreflightCheck), pass func(string), passWith func(string, string), fail func(string, string, string)) {
	source, host := p.releaseSource(app)
	if source == nil {
		fail("release_exists", "provider_unsupported", fmt.Sprintf("The preflight cannot look up releases of provider %q on this server; the release, size, digest and ELF checks were not run.", store.NormalizeProvider(app.Provider)))
		return
	}
	info, err := source.AssetInfo(ctx, app.GithubRepo, tag, app.ArtifactName)
	switch {
	case errors.Is(err, ErrReleaseNotFound):
		fail("release_exists", "artifact_not_found", fmt.Sprintf("%s has no release %q for %s.", host, tag, app.GithubRepo))
		return
	case errors.Is(err, ErrGitHubAuth):
		fail("release_exists", "github_auth", "GitHub refused the stored credential. Check the GitHub token.")
		return
	case errors.Is(err, ErrGitLabAuth):
		// The failure codes have no provider-neutral credential code; github_auth would send the
		// owner to the wrong token, so the code is the generic one and the hint names GitLab.
		fail("release_exists", "download_failed", "GitLab refused the stored credential. Check the GitLab token (read_api) on the GitLab settings page.")
		return
	case errors.Is(err, ErrAssetNotFound):
		pass("release_exists")
		fail("artifact_present", "artifact_not_found", fmt.Sprintf("The release has no asset named %q.", app.ArtifactName))
		return
	case err != nil || info == nil:
		fail("release_exists", "download_failed", host+" could not be reached. Try again.")
		return
	}
	pass("release_exists")
	pass("artifact_present")

	// One ranged read of the asset's start serves the ELF checks and, when the release does not
	// say how large the asset is (GitLab), the size. The check order stays the same either way.
	pre, preErr := (*PrefixResult)(nil), error(nil)
	readPrefix := func() {
		if pre == nil && preErr == nil {
			pre, preErr = p.cfg.Prefix(ctx, info.DownloadURL, info.Headers, deploy.ELFHeaderSize)
			if preErr == nil && pre == nil {
				preErr = errors.New("no prefix")
			}
		}
	}
	if info.SizeUnknown {
		readPrefix()
		if preErr == nil && pre.Size > 0 {
			checkArtifactSize(pre.Size, pass, fail)
		} else {
			passWith("artifact_size", "The release does not say how large the asset is; the download enforces the limit.")
		}
	} else {
		checkArtifactSize(info.Size, pass, fail)
	}

	switch {
	case deploy.HasUsableSHA256Digest(info.Digest):
		pass("digest_present")
	case app.RequireDigest:
		fail("digest_present", "artifact_digest_missing", "The release publishes no sha256 digest and this app requires one.")
	default:
		passWith("digest_present", "The release publishes no sha256 digest; the deploy goes on without verifying it.")
	}

	readPrefix()
	if preErr != nil {
		fail("elf_magic", "download_failed", "The start of the asset could not be read. Try again.")
		return
	}
	var ae *deploy.ArtifactError
	switch err := deploy.CheckELFHeader(pre.Bytes); {
	case err == nil:
		pass("elf_magic")
		pass("elf_arch")
	case errors.As(err, &ae) && ae.Code == deploy.CodeArtifactArchMismatch:
		pass("elf_magic")
		fail("elf_arch", ae.Code, "The binary is built for another architecture than this host. Call get_context for the architecture to build for.")
	default:
		fail("elf_magic", deploy.CodeArtifactInvalidELF, "The asset is not a Linux executable (ELF).")
	}
}

// checkArtifactSize is the artifact_size check of a known size.
func checkArtifactSize(size int64, pass func(string), fail func(string, string, string)) {
	switch {
	case size <= 0:
		fail("artifact_size", "artifact_empty", "The asset is empty.")
	case size > deploy.MaxArtifactBytes:
		fail("artifact_size", "artifact_too_large", fmt.Sprintf("The asset is larger than the %d MiB a deploy accepts.", deploy.MaxArtifactBytes>>20))
	default:
		pass("artifact_size")
	}
}
