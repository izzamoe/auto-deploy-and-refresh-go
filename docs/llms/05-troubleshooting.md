# Failure symptoms and their causes

> Most failures are the artifact contract, not the pipeline. Map the symptom to the cause here before changing the workflow.

## The webhook call itself failed

| Symptom | Cause | Fix |
| --- | --- | --- |
| `401` | Token rotated in the admin UI, or `DEPLOY_TOKEN` secret holds a stale value. Also raised when the `Bearer ` prefix is missing. | Reissue the token and update the CI secret. |
| `400 missing or empty tag` | The JSON body was not sent, or `tag` interpolated to an empty string — usually a workflow triggered by something other than a tag push, so `GITHUB_REF_NAME` is a branch. | Restrict the trigger to `push: tags:`, or derive the tag explicitly. |
| `429` | Too many failed webhook authentications from this address in a minute (30 per minute); the response has `Retry-After`. | Fix the token; wait for the delay. |
| `503 queue full` | More than the configured maximum (default 10) deploys pending for this app. | Back off and retry. Usually means earlier deploys are stuck or the app is being spammed. |
| Connection refused / timeout | The webhook URL is wrong, or the server is not publicly reachable from GitHub's runners. | Confirm the URL with the owner. |

## The webhook returned 202 but nothing deployed

The pipeline is done at this point; these fail inside the server and show up on the app's
history page. Every failed job carries a stable `failureCode` (job object, history page, and
the `autodeploy_get_deploy` / `autodeploy_diagnose_failed_deploy` tools). Match on the code,
not on the message text.

| `failureCode` | Cause |
| --- | --- |
| `artifact_not_found` / `download_failed` | Asset filename does not match the configured artifact name **exactly**, or the tag has no such asset, or the release was still uploading when the webhook fired (retryable), or the download kept failing after retries. |
| `github_auth` | GitHub refused access (401/403): the server's GitHub token is missing, expired or cannot read the repository. Owner-side. |
| `artifact_invalid_elf` | The asset is not a Linux ELF executable: an archive (`.zip`, `.tar.gz`), an installer, a script or a non-Linux build. Publish the raw binary. |
| `artifact_arch_mismatch` | The binary is an ELF for another CPU architecture than this host. It is rejected **before** anything is installed, so the running version is untouched. Rebuild for the host architecture (see `/llms.txt`). |
| `artifact_empty` | The build produced a zero-byte or truncated file — usually a build step that failed without failing the job. |
| `artifact_too_large` | Asset exceeds 100 MiB. Build with `-ldflags "-s -w"`. |
| `artifact_digest_mismatch` / `artifact_digest_missing` | The release's published SHA-256 for the asset does not match the download, or the app requires a digest and the release publishes none. Rebuild and republish the asset. |
| `unit_missing` / `restart_failed` | The systemd unit configured for the app does not exist on the host, or systemd could not restart it. Owner-side configuration, not a pipeline problem. |
| `health_timeout` / `health_crashloop` / `health_url_failed` | The unit was not stably `active` within the app's startup window, restarted itself while being watched (or during the soak window, if one is set), or the configured `healthUrl` did not answer 2xx in time. The server rolls back; see the next section. |
| `rollback_unavailable` / `rollback_unhealthy` / `rollback_failed` | There was no previous binary to go back to (first deploy), or the restored binary is unhealthy too, or it could not be restored. The owner must look at the host. |
| `app_invalid` | The app was stored before input validation became stricter (binary path, service name, repository or artifact name). Owner-side: open the app in the admin UI, correct the field, save. |
| `install_failed` / `unit_write_failed` | Writing the binary, unit or env file on the host failed (permissions, read-only filesystem, disk full). Owner-side. |

Other codes (`canceled`, `interrupted`, `process_crashed`, `superseded`, `app_disabled`,
`internal_error`) say what they mean; the closed list with a hint and a `retryable` flag for
each is the `FailureCode` enum of the OpenAPI document.

A self-deploy of this server's own release asset is a special case: the project's release
asset is a `.zip`, not a raw binary, so it cannot be deployed through the app pipeline
as is (`artifact_invalid_elf`). Publish the raw binary as a separate asset for an app, or
install the server's release with its own installer.

## Diagnosing a rollback

A rollback (`health_timeout`, `health_crashloop` or `health_url_failed`) means the binary
downloaded, validated, and installed cleanly — so the artifact contract was satisfied and
the problem is the application itself. Likely causes, in order:

1. **Missing runtime configuration.** The app crashes on startup for want of an
   environment variable. These are managed per app in the admin UI, not by the pipeline.
2. **Slow startup.** The service needs longer than the app's `startupTimeoutSec` (default
   30 s, 5–300) to become stably `active`. Raise `startupTimeoutSec` for an app that is
   slow to start, or fix the startup.
3. **Crash after start.** The service starts, then dies later. The default check only
   watches the startup window. Set `soakSec` (0–600, default 0 = no soak) on the app and the
   server keeps watching for that long after the app is healthy; a crash or a rising
   restart counter in that window is `health_crashloop` and is rolled back.
4. **Dynamic linking.** A binary built with `CGO_ENABLED=1` may need shared libraries the
   host lacks. Build with `CGO_ENABLED=0` when possible.

A binary for the wrong architecture is not on this list: it is rejected before install as
`artifact_arch_mismatch` (this host is `{{GOOS}}/{{GOARCH}}`; `file <asset>` should report
`{{ARCH_UNAME}}`).

The units this server writes use `Restart=on-failure`, so a crashing app is restarted by
systemd and can report `active` between crashes. The health check therefore also watches the
restart counter (`NRestarts`): a restart during the startup window or the soak window is a
crash loop, not a success. Outside those windows a "successful" deploy is still not proof
the application stays healthy. Check the app's logs from the admin UI, or let the crash-loop
notification tell you.

## Deploy never appears at all

If the history page shows no new job, the webhook never reached the server. Check the
pipeline's own logs for the curl step — a non-fatal `curl` without `-f`/`set -e` will
happily swallow a connection error and let the job go green.
