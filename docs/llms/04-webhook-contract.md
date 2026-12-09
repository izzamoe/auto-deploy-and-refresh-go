# Webhook reference

> `POST /webhook` with `Authorization: Bearer <app-token>` and `{"tag": "v1.2.3"}`. 202 means queued, 200 means the same tag is already in flight; both return a `jobId`. Neither means the deploy succeeded — wait on `GET /deploy/v1/jobs/{jobId}/wait` with the same token for the outcome.

Your pipeline calls three endpoints, all with the same per-application token (the "deploy
token"): `POST /webhook`, `GET /deploy/v1/jobs/{jobId}` and `GET /deploy/v1/jobs/{jobId}/wait`.
Everything else on this server is the admin UI and its JSON API (`/admin/api/v1`), which
needs an admin session or an admin API token that your pipeline does not have. The deploy
token is not accepted there, and an admin API token (`adt_…`) is not accepted on the deploy
endpoints.

## Request

```http
POST /webhook HTTP/1.1
Host: <this server>
Authorization: Bearer <token issued for one application>
Content-Type: application/json

{"tag": "v1.2.3"}
```

`tag` must be the tag the GitHub Release was published under — it is substituted directly
into the asset download URL. The body accepts no other fields; artifact name, repository,
and target service all come from the app's stored configuration, not from the request.

## Responses

| Status | `status` | Meaning | What your pipeline should do |
| --- | --- | --- | --- |
| 202 | `queued` | Accepted; the deploy runs in the background. The body names the new job. | Wait on `waitUrl`. |
| 200 | `duplicate` | This tag is already queued or running for this app. The body names that job. | Wait on `waitUrl` — it is not an error. |
| 400 | `error` | Body unparseable, or `tag` missing/empty (only once the token is accepted). With `code` `staging_not_passed`: this app requires its staging app to have run the tag to a successful end first (see below), and nothing was queued. | Fail; the request is malformed, or deploy the tag to the staging app first. |
| 401 | `error` | No `Bearer` prefix, or no enabled app matches the token hash. The token is checked before the body is read. | Fail; the token is wrong or was rotated. |
| 429 | `error` | Too many failed authentications from this address (30 per minute); carries `Retry-After`. Requests with a valid token are not counted. | Fix the token; retry after the delay. |
| 503 | `error` | The app's queue is full (default 10 pending). | Back off and retry; do not fail hard. |
| 500 | `error` | Internal failure while enqueueing. The body is the fixed `internal error`; details are in the server log. | Retry once, then fail. |

**Staging before production.** An owner can pair an app with a staging app and turn on
`requireStagingPass`. A deploy of that app (webhook, admin, retry or MCP) is then accepted only
for a tag that the staging app has already deployed successfully — the soak window included, and
not rolled back. Anything else is refused and queues nothing: `staging_not_passed`, as a 400 here
(so the `status` values above stay the same) and as a 409 in the admin API. Run the staging
deploy first and wait for it, then deploy production.

Every error body also carries a machine-readable `code` (for example `rate_limited`,
`internal_error`) and every response an `X-Request-ID` header; clients that ignore both keep
working. A 401 is deliberately identical whether the token is malformed or simply unknown —
it never reveals which applications exist.

A 202 or 200 body also carries the job handle (fields older clients simply ignore):

```json
{"status": "queued", "tag": "v1.2.3", "jobId": "9f3c…", "statusUrl": "/deploy/v1/jobs/9f3c…", "waitUrl": "/deploy/v1/jobs/9f3c…/wait"}
```

## Job status for CI

`GET /deploy/v1/jobs/{jobId}` and `GET /deploy/v1/jobs/{jobId}/wait?timeout=<seconds>`,
both with `Authorization: Bearer <app-token>`:

```json
{"jobId": "9f3c…", "appName": "kas", "tag": "v1.2.3", "trigger": "webhook", "status": "failed",
 "terminal": true, "phase": "healthcheck", "failureCode": "health_crashloop", "retryable": null,
 "hint": null, "rolledBack": true, "createdAt": "2026-12-07T10:00:00Z",
 "startedAt": "2026-12-07T10:00:01Z", "finishedAt": "2026-12-07T10:00:41Z"}
```

- `status` is `pending`, `in_progress`, `cancel_requested`, `succeeded`, `failed` or
  `canceled`; `terminal` is true for the last three. `failureCode` is null unless the job failed or was
  canceled.
- The answer never contains logs, the raw error message, environment values or host paths.
  Read the logs in the admin UI.
- A job of another application answers 404 exactly like a job that does not exist.
- `wait` returns as soon as the job ends (within a second), or after the server's hold limit
  (about 25 s, at most 40 s) with the current, non-terminal state and the header
  `X-Wait-Timeout: true` — call it again until `terminal` is true. `timeout` is 1–600
  seconds (default 60); anything else is a 400.
- At most 4 waits at once per token (32 per server); more answer 429 with `Retry-After: 5`.
- Failed authentications here and on `/webhook` count in the same 30-per-minute window.

## What happens after 202

The queued job runs through these phases, visible on the app's history page:

1. **Download** — `https://github.com/{repo}/releases/download/{tag}/{artifact}`
2. **Validate** — non-empty, ≥4 bytes, ELF magic for the host architecture, ≤100 MiB; when
   the release publishes a SHA-256 `digest` for the asset it must match (an app with
   `requireDigest` refuses an asset that has none)
3. **Backup** — current binary copied to `<binary>.bak`
4. **Install** — new binary written, `chmod 0755` and swapped in atomically (a crash in
   the middle is recovered at the next start)
5. **Restart** — `systemctl restart <unit>`
6. **Health check** — three consecutive samples two seconds apart in which
   `systemctl is-active <unit>` reports `active` and the restart counter (`NRestarts`)
   has not moved, within the app's `startupTimeoutSec` (default 30 s); when the app has a
   `healthUrl` it must also answer 2xx. When the app has a `soakSec` the server then keeps
   watching it for that long (every 10 s) and a crash or a restart in that window fails
   the deploy too
7. **Rollback** — on health-check failure, `.bak` is restored and the unit restarted again

A unit that takes longer than `startupTimeoutSec` to become ready, or that restarts itself
while it is watched (a crash loop), is rolled back even though the binary is fine. The
job then carries the `failureCode` `health_timeout`, `health_crashloop` or
`health_url_failed`.
