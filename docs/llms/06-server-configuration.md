# Server configuration (operator reference)

> Not needed to write a pipeline. This is for whoever runs the auto-deploy instance itself: process-level settings come from environment variables, per-application settings live in SQLite and are edited through the admin UI.

## Environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `LISTEN_ADDR` | `:9000` | HTTP listen address. |
| `DEPLOY_QUEUE_DB_PATH` | `deploy-queue.db` | SQLite file holding all persistent state. |
| `DEPLOY_QUEUE_MAX` | `10` | Max pending deploys per application; must be a positive integer or startup fails. |
| `DOWNLOAD_DNS` | `1.1.1.1` | DNS resolver used for release downloads. |
| `SESSION_KEY_PATH` | `session.key` next to the database | Signing key of the admin sessions; created with mode 0600 on first start. Deleting it signs everyone out. |
| `COOKIE_SECURE` | `true` | `Secure` flag and `__Host-` name of the session cookie. Serving the admin over plain HTTP requires `COOKIE_SECURE=false`, otherwise the browser drops the cookie and login silently fails. |
| `TRUSTED_PROXY_CIDRS` | empty | Comma-separated CIDRs/IPs of the reverse proxy whose `CF-Connecting-IP`/`X-Forwarded-For` are trusted as the client address. **Required behind Cloudflare, `cloudflared` or any proxy** (see below). |
| `GITHUB_TOKEN` | empty | Raises the GitHub API rate limit and enables private-repository artifact downloads. Can also be stored in the database from the admin UI. |
| `ARTIFACT_WAIT_SEC` | `120` | How long a deploy started by the webhook waits for the release asset when the release exists but the asset is not uploaded yet (the publish race of CI): it asks again every 20 s and then fails with `artifact_not_found`. `0` turns the wait off; a negative or non-numeric value fails startup. A release that does not exist, manual deploys and retries never wait. |
| `GITLAB_TOKEN` | empty | GitLab access token (`read_api`) for apps whose provider is `gitlab`: reads releases and downloads assets of private projects. Can also be stored in the database from the admin UI, which wins. |
| `GITLAB_BASE_URL` | `https://gitlab.com` | GitLab instance for `gitlab` apps; set it for a self-managed GitLab. Can also be stored from the admin UI, which wins. |
| `SELF_SERVICE_NAME` | `auto-deploy.service` | This service's own systemd unit, read by the admin log viewer. |
| `JOB_WAIT_MAX_HOLD` | `25s` | How long one `GET /admin/api/v1/jobs/{jobId}/wait` request is held open before it answers with the job's current state (the client asks again). A Go duration such as `25s`; a value above `40s` is capped at `40s` because the server's write timeout is 45 s; zero, negative or unparsable fails startup. |
| `JOB_WAIT_PER_CREDENTIAL` | `4` | Concurrent job waits one credential (a session user or an API token) may hold. One more is answered `429` with `Retry-After: 5`. A positive integer or startup fails. |
| `JOB_WAIT_GLOBAL` | `32` | Concurrent job waits the whole server holds; beyond it `429` as above. A positive integer or startup fails. |
| `AUDIT_RETENTION_DAYS` | `90` | Age in days after which rows of the audit log (`GET /admin/api/v1/audit`) are deleted; a sweep runs at start and then hourly. A positive integer or startup fails. |
| `LEGACY_TOKEN_CREATE` | `true` | While `true`, creating an API token without `scopes` still makes a full-access (`legacy_full`) token, as in v1.18.0. Set `false` to require scopes and app ids for every new token: a request without them is answered `400` with the field code `scopes_required`. Tokens that already exist are not changed. Accepts `true`/`false`, `1`/`0`, `yes`/`no`, `on`/`off`; anything else fails startup. |
| `APP_ENV_DIR` | `/etc/auto-deploy/env` | Directory of the per-app environment files. The generated unit of an app that has environment variables carries `EnvironmentFile=<dir>/<unit name without .service>.env` instead of inline `Environment=` lines, so the values are not visible in the unit file or in `systemctl cat`. Each file is mode 0600 and the directory 0700; the file is written when the app's unit or configuration is applied and removed when the app has no variable left. Must be an absolute path or startup fails. |
| `RELEASE_CACHE_PER_APP` | `3` | Validated binaries of the last N releases of every app kept on disk (next to the database) so a rollback works without GitHub; the installed one is never evicted; `0` turns the cache off; a negative or non-numeric value fails startup. |
| `SERVICE_WATCH_INTERVAL` | `5s` | Round interval of the shared systemd watcher behind the realtime service status; a duration or whole seconds, kept within 2 s..60 s. An invalid value is logged and the default is used. |

## Bootstrap-only variables

`WEBHOOK_SECRET`, `DEPLOY_BINARY_PATH`, `DEPLOY_SERVICE_NAME`, `GITHUB_REPO`, and
`ARTIFACT_NAME` seed a single application on first startup when the registry is empty.
Once any application exists they are ignored — manage applications in the admin UI at `/admin/`.

## Per-application settings

Held in SQLite, not in the environment, and edited on the app's page in the admin UI:
target binary path, systemd unit name, release provider (`github` or `gitlab`), repository
path, artifact name, enabled flag, the
token hash, per-app environment variables injected into the deployed unit, and per-app
command-line arguments appended to that unit's `ExecStart` line after the binary path.

Environment variables and arguments are written into the unit file, so they only reach the
service once the operator regenerates and applies the service unit and restarts it — a
deploy on its own does not pick up a change to either.

These are the values a pipeline author must be told; see the table in *Read this first*.

## Admin accounts and sessions

There are no admin credentials in the environment. The first account of a fresh database
(`admin`) gets a random password that is written to `initial-admin-password` next to the
database (mode 0600, never logged); the owner reads it, signs in at `/admin/` and must
change it, which deletes the file. The retired username/password variables of earlier
releases are ignored (a start-up warning names them).

Signing in (`POST /admin/api/v1/session`, from the sign-in page) issues a server-side
session in an httpOnly cookie: idle timeout 12 hours, absolute limit 7 days. Every route
marked *admin session* in the endpoint table requires that cookie or an admin API token
(`Authorization: Bearer adt_...`, created on the account page, shown once; tokens cannot
manage accounts or tokens). Scripts that speak HTTP Basic keep working with the API token
as the password (the user name is ignored); the account password is never accepted as a
Basic credential. Deploy (webhook) tokens do not work on admin routes, and no
admin credential is needed for `/webhook`. Sign-in attempts are rate limited (5 per 15
minutes per address and user, 20 per minute per address).

## Behind Cloudflare, cloudflared or a reverse proxy

Rate limits and the audit log use the client address. Behind a proxy the socket peer is
the proxy, so the real address is read from `CF-Connecting-IP` / `X-Forwarded-For` **only
when the peer is inside `TRUSTED_PROXY_CIDRS`**. Setting it is a required step:

- `cloudflared` on the same host: `TRUSTED_PROXY_CIDRS=127.0.0.1/32`.
- Cloudflare connecting directly: the published Cloudflare ranges, comma separated.
- Another reverse proxy: that proxy's address or network.

If it is empty while a request carries one of those headers, the headers are ignored and
one warning is logged; every visitor then shares the proxy's single rate-limit bucket.
