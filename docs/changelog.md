# Changelog

Every release of auto-deploy, newest first. The admin panel shows this file on the
Change logs page. Items cite the tag or the commit they come from.

## v1.20.0 — 2026-12-09

### Added
- Scoped API tokens: a token carries scopes (`apps:read`, `logs:read`, `deploy`, `config:write`, `secrets:write`, `dangerous`, `audit:read`), optional app grants and an expiry; every route is default-deny against a static scope registry (af1ab6f, 2771fe1, b3ebe40).
- A token that tries a dangerous action gets `approval_required` and can propose it instead; the owner approves it on the new Approvals page and the agent runs it once, only for the state that was approved (e3ca251, e16b4f6).
- Secret environment variables: a per-variable secret flag, values masked for scoped tokens with a fingerprint, `PATCH` for env changes, and units that read an `EnvironmentFile=` with mode 0600 instead of carrying values (5303cff, 2ec7dde, 8d415a1).
- Redaction of secret values on every read path: job logs, history errors, live app logs and the server journal (8c1d7e9, e8f2942).
- A persistent audit log with `GET /admin/api/v1/audit` and an Audit page; every mutation writes one row naming the token (aef42e6, 8720369, 183aecd).
- Job handles: the webhook and manual deploy answer with `jobId`, `statusUrl` and `waitUrl`, and `GET /deploy/v1/jobs/{jobId}` with a long-poll `/wait` lets a CI job follow its deploy with the deploy token (ba1b581, 048b423, 03d137b).
- Stable failure codes with a hint and a retryable flag on every failed job, and `Idempotency-Key` on the webhook and the manual deploy (dc61801, 6ac7651, 5a47619).
- A webhook deploy waits for a release asset that is still uploading (`ARTIFACT_WAIT_SEC`, default 120 s) before it gives up with `artifact_not_found` (f5c3094).
- Explicit rollback to the previous release or to a tag that ran before, served from a local release cache without GitHub (17dce5d, 52acd04).
- Deploy preflight (`POST /apps/{id}/deploy?dryRun=true`) with twelve ordered checks and no job created (cf38337).
- Atomic config apply: env, flags and args change in one queued job with the health check and a rollback (15003cc).
- A stateless MCP server at `/mcp` with fifteen `autodeploy_*` tools shaped by the token's scopes, and the `auto-deploy ctl` command line client (bae5ae9, 36cc50e, 0e49d44).
- Health gate v2: per-app `startupTimeoutSec` (5 to 300 s) and an optional `soakSec` watch window after a healthy start, plus a background crash-loop watcher (6a26018, 922092d).
- Manifest `auto-deploy.yaml`: plan, show what needs approval, apply once (88b87f6, 170e8e4).
- Register an app through a proposal, with the webhook secret answered once (e3c895a).
- Staging before production: an app with `requireStagingPass` only deploys a tag that its staging app already ran to a successful end; otherwise `staging_not_passed` (f4ab0fd).
- Deploy notifications that name the job, the failure code and a link to the history page; outgoing webhooks signed with HMAC-SHA256 for `deploy.finished`, `proposal.created` and `crashloop.detected` (61d637e, 98e2d2e).
- An agent operations guide generated from the running build at `/llms/07-agent-operations.md`, and a troubleshooting guide keyed by failure code (9b947b9, 9b1162e).
- GitLab apps in the agent features: proposals, app registration and manifests take `provider`, the preflight and the app context read GitLab releases on GitLab, a missing GitLab asset is `artifact_not_found` and a webhook deploy waits for it, and the GitLab settings are a password-approved `gitlab.config` proposal for tokens (0786cfd, 40870fa, 12c5f19).

### Changed
- The troubleshooting guide no longer lists a wrong architecture as a rollback cause: it is rejected before install as `artifact_arch_mismatch` (9b1162e).
- Migrations v3, v4 and v5 only add columns and tables, so the previous binary still starts on an upgraded database; they come after migration v2 of the release provider, which databases running 35bdbf6 already recorded (188a62e, 31bbb5f, ad75ba3, ba20be1).
- `auto-deploy` refuses an unknown command-line argument instead of starting the server (8ec73f7).

### Security
- A token's hash is stored with a `v2:` prefix, so after a downgrade a scoped token becomes a 401 instead of a full-access token (d95e1ed).
- GitHub and Telegram secrets are masked as a fixed marker with a fingerprint, with no length and no trailing characters (4e0eae9).
- The GitLab token is never returned by the API, proposals hold only its fingerprint, and GitLab token formats and `PRIVATE-TOKEN` values are redacted from logs (35bdbf6, 0786cfd, 6d1c8f7).

## v1.19.0 — 2026-12-08

### Added
- Per-app release provider: an app deploys from GitHub (default) or from a GitLab release, with the GitLab project path (nested groups allowed), the asset link resolved through the GitLab Releases API, a GitLab settings page and `/admin/api/v1/settings/gitlab` for the instance URL and token (35bdbf6).

## v1.18.0 — 2026-11-27

### Added
- Realtime admin: one WebSocket protocol 3 with topics for apps, jobs, stats, settings, account and live system logs, so no page polls any more (b2c5345, d29a43e).
- A shared service watcher that checks every unit with one batched `systemctl is-active` per round and tells every open tab (1ac3851).
- Live system logs from a single shared `journalctl -f` with replay for late joiners (46d197a).
- A four-state connection indicator (live, reconnecting, resyncing, offline) and a polite announcement of changes made in other sessions (e978264, b525f97).
- An edit conflict notice when an app changes in another session, without overwriting what you type (dbc501f).

### Changed
- Dialogs and routes of the admin load on intent (hover or focus) and the English dictionary loads only for the English UI, keeping the dashboard under 15 kB of JavaScript (b82016b, c40d7f3, 54bab9d).
- The admin's text assets are gzip-compressed once at start and served with the right `Vary` and `ETag` (c9efa39).
- The release list is cached for 60 s per repository and then revalidated (7b586a3).

### Security
- A protocol 3 socket is closed with 4401 at once when its token is revoked, and an idle tab no longer extends its session (333cc08, bfb33ab).
- A socket that floods operations is closed with 4429 and a content-free audit entry (d9400c0).

## v1.17.0 — 2026-11-25

### Added
- A new admin built with Next.js and embedded in the binary: dashboard, apps, history, logs, GitHub and Telegram settings, and an account page, in Indonesian and English, light and dark (b10f130, 87b33fa, 73fbee3).
- Browser sign-in with signed server-side sessions, API tokens shown once (`adt_...`) and a random first password written to `initial-admin-password` (4e3eaff, a50ee00, 47f2f40).
- A versioned `/admin/api/v1` with one error envelope and an OpenAPI contract, plus typed TypeScript clients generated from it (3d9c40b, 4d0da9a).
- Health check that needs three active samples with a stable restart counter, and an optional HTTP health URL (a7cfd0b).
- ELF type, architecture and release digest verification of every artifact, with an optional `require_digest` (7e0003b).
- `auto-deploy upgrade` resolves a pinned tag and verifies `install.sh` and the archive against `SHA256SUMS` (7f510ee).

### Changed
- Binary replacement is atomic with a backup, fsync and a recovery marker; an interrupted deploy is recovered at start (35e82cc, cf34ca1).
- A failed restart restores and restarts the previous binary and marks the job as rolled back (407bcf1).
- Job history keeps 200 jobs per app and job logs are capped (90c045b).

### Fixed
- Download redirects no longer leak the `Authorization` header (7470515).
- Systemd unit values escape `%` and `$` (45d2d7c).

### Security
- Security headers (CSP with script hashes, nosniff, frame options, HSTS) on every response (9aaa557).
- A failed webhook authentication limit of 30 per minute per address, and a trusted proxy list for the real client address (128884b, ba160c8).
- A webhook secret chosen by a client needs at least 32 characters (128884b).

## v1.16.0 — 2026-08-03

### Added
- Per-app command-line arguments, configured in the admin and written to the service unit (7c385e8).

## v1.15.0 — 2026-08-02

### Added
- `/llms.txt` and `/llms-full.txt`: documentation for AI agents, generated from the code and published without authentication (c0f28ca).

### Changed
- CI fails when the generated `llms.txt` drifts, and the release version is stamped into the binary (32ab35a).

## v1.14.0 — 2026-07-17

### Added
- Webhook snippets are shown on the app edit form (69d6ffd).

### Changed
- Deploy history logs are limited to the run window of the deploy (e0526eb).
- The GitHub release body is the annotated tag message (d76cb57).

## v1.13.0 — 2026-07-17

### Fixed
- The active-jobs duplicate lookup is cached, and two concurrency races around it are closed (a8bf5b9).

## v1.12.0 — 2026-07-16

### Changed
- Webhook secret hash lookups are cached, and a loopback-only pprof endpoint is available (00e429e).
